package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"time"

	"frameworks/cli/pkg/backup"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
)

func newAssetShareCmd() *cobra.Command {
	var service, expires, destination, credentialsFile string
	cmd := &cobra.Command{
		Use:   "share <playback-id|chapter-id|artifact-hash>",
		Short: "Issue a media download link or copy the media to a supplied S3 bucket",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lifetime, err := parseAssetShareLifetime(expires)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var dest *url.URL
			if destination != "" {
				dest, err = parseAssetShareDestination(destination)
				if err != nil {
					return err
				}
			} else if credentialsFile != "" {
				return fmt.Errorf("--credentials-file requires --push")
			}
			return withOperatorAssetCell(ctx, args[0], service, func(rpc context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				grant, callErr := issueAssetShare(rpc, assetShareCalls{
					record: func(_ context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
						return recordDiagnosticAccess(ctx, req)
					},
					share: client.ShareAsset,
				}, identity, lifetime, destination, service)
				if callErr != nil {
					return callErr
				}
				if dest != nil {
					if pushErr := pushSharedAsset(ctx, dest, credentialsFile, grant); pushErr != nil {
						return pushErr
					}
				}
				return writeAssetShare(cmd.OutOrStdout(), grant, destination, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&expires, "expires", "15m", "download-link lifetime (up to 7d)")
	cmd.Flags().StringVar(&destination, "push", "", "upload to an exact s3://bucket/object-key destination")
	cmd.Flags().StringVar(&credentialsFile, "credentials-file", "", "AWS shared credentials file for the destination")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	return cmd
}

func parseAssetShareLifetime(raw string) (time.Duration, error) {
	normalized, err := normalizeDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("--expires: %w", err)
	}
	lifetime, err := time.ParseDuration(normalized)
	if err != nil || lifetime < time.Second || lifetime > 7*24*time.Hour {
		return 0, fmt.Errorf("--expires must be between 1 second and 7 days")
	}
	return lifetime, nil
}

func parseAssetShareDestination(raw string) (*url.URL, error) {
	dest, err := url.Parse(raw)
	if err != nil || dest.Scheme != "s3" || dest.Hostname() == "" || dest.Port() != "" || dest.User != nil || dest.RawQuery != "" || dest.Fragment != "" ||
		dest.Path == "" || dest.Path == "/" || path.Clean(dest.Path) != dest.Path {
		return nil, fmt.Errorf("--push requires a bucket and an exact object key (s3://bucket/path/file)")
	}
	return dest, nil
}

func pushSharedAsset(ctx context.Context, destination *url.URL, credentialsFile string, grant *foghornpb.ShareAssetResponse) error {
	var options []func(*awsconfig.LoadOptions) error
	if credentialsFile != "" {
		options = append(options, awsconfig.WithSharedCredentialsFiles([]string{credentialsFile}))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return fmt.Errorf("load destination S3 credentials: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	s3client := s3.NewFromConfig(cfg, func(opts *s3.Options) {
		opts.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL_S3") != "" || os.Getenv("AWS_ENDPOINT_URL") != ""
		opts.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		opts.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	store := backup.NewS3Prefix(s3client, destination.Host, path.Dir(destination.Path))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, grant.GetDownloadUrl(), nil)
	if err != nil {
		return fmt.Errorf("media download grant is invalid")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("could not read media from the storage endpoint")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("media storage returned HTTP %d", resp.StatusCode)
	}
	if size := grant.GetSizeBytes(); size <= 0 || (resp.ContentLength >= 0 && resp.ContentLength != size) {
		return fmt.Errorf("media content length does not match the stored object")
	}
	writer, err := store.CreateExclusive(ctx, path.Base(destination.Path))
	if err != nil {
		return err
	}
	count, copyErr := io.Copy(writer, io.LimitReader(resp.Body, grant.GetSizeBytes()+1))
	if copyErr != nil || count != grant.GetSizeBytes() {
		writer.Abort()
		return fmt.Errorf("media transfer did not complete (%d of %d bytes)", count, grant.GetSizeBytes())
	}
	return writer.Commit()
}

func writeAssetShare(w io.Writer, grant *foghornpb.ShareAssetResponse, destination string, jsonOutput bool) error {
	if jsonOutput {
		report := map[string]any{"filename": grant.GetFilename(), "size_bytes": grant.GetSizeBytes()}
		if destination == "" {
			report["download_url"], report["expires_at"] = grant.GetDownloadUrl(), grant.GetExpiresAt().AsTime().Format(time.RFC3339)
		} else {
			report["destination"] = destination
		}
		return json.NewEncoder(w).Encode(report)
	}
	if destination != "" {
		_, err := fmt.Fprintf(w, "Copied %d bytes to %s\n", grant.GetSizeBytes(), destination)
		return err
	}
	_, err := fmt.Fprintf(w, "%s\nExpires %s\n", grant.GetDownloadUrl(), grant.GetExpiresAt().AsTime().Format(time.RFC3339))
	return err
}

type assetShareCalls struct {
	record func(context.Context, *commodorepb.AdminRecordDiagnosticReadRequest) error
	share  func(context.Context, *foghornpb.ShareAssetRequest) (*foghornpb.ShareAssetResponse, error)
}

// issueAssetShare records the operator's grant in Commodore's operator audit
// before Foghorn signs it, so no grant exists without its record.
func issueAssetShare(ctx context.Context, calls assetShareCalls, identity *commodorepb.AdminResolveAssetResponse, lifetime time.Duration, destination, service string) (*foghornpb.ShareAssetResponse, error) {
	detail := "lifetime=" + lifetime.String()
	if destination != "" {
		detail += " push=" + destination
	}
	if err := calls.record(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{
		Kind: "asset-share", TargetId: identity.GetTenantId() + "/" + identity.GetArtifactHash(), Service: service, Detail: detail,
	}); err != nil {
		return nil, diagnosticAccessError("asset-share", err)
	}
	return calls.share(ctx, &foghornpb.ShareAssetRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), ExpiresSeconds: int64(lifetime / time.Second),
		Name: identity.GetDownloadName(),
	})
}
