package cmd

import (
	"context"
	"crypto/md5" //nolint:gosec // The S3 Content-MD5 header verifies transport integrity.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

func newAssetRestoreCmd() *cobra.Command {
	var from, service string
	cmd := &cobra.Command{
		Use:   "restore <playback-id|chapter-id|artifact-hash>",
		Short: "Publish a verified backup as a new media attempt on its storage backend",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" {
				return fmt.Errorf("--from requires a media backup file or HTTP(S) URL")
			}
			return withOperatorAssetCell(cmd.Context(), args[0], service, func(ctx context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				return runAssetRestore(ctx, cmd.OutOrStdout(), client, identity, from, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "media backup file or HTTP(S) download URL")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	return cmd
}

func runAssetRestore(ctx context.Context, w io.Writer, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse, from string, jsonOutput bool) error {
	file, cleanup, err := openAssetRestoreSource(ctx, from)
	if err != nil {
		return err
	}
	defer cleanup()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("restore source must be a nonempty media file")
	}
	container, err := probeAssetRestoreContainer(ctx, file.Name(), from)
	if err != nil {
		return err
	}
	sourceDigest, err := assetRestoreDigest(file, info.Size())
	if err != nil {
		return err
	}
	begin, err := client.BeginAssetRestore(ctx, &foghornpb.BeginAssetRestoreRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), Sha256: sourceDigest,
		SizeBytes: info.Size(), Container: container,
	})
	if err != nil {
		return err
	}
	if begin.GetStatus() == "uploading" {
		if err = uploadAssetRestoreParts(ctx, file, info.Size(), begin); err != nil {
			return err
		}
		currentDigest, digestErr := assetRestoreDigest(file, info.Size())
		if digestErr != nil || sourceDigest != currentDigest {
			return fmt.Errorf("source changed during upload; the attempt was not published")
		}
	}
	if begin.GetAttemptId() == "" {
		return fmt.Errorf("missing restore attempt in Foghorn response")
	}
	result, err := client.CompleteAssetRestore(ctx, &foghornpb.CompleteAssetRestoreRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), AttemptId: begin.GetAttemptId(),
	})
	if err != nil {
		return err
	}
	return writeAssetRestore(w, result, jsonOutput)
}

func openAssetRestoreSource(ctx context.Context, from string) (*os.File, func(), error) {
	if !strings.HasPrefix(from, "https://") && !strings.HasPrefix(from, "http://") {
		file, err := os.Open(from)
		if err != nil {
			return nil, nil, err
		}
		return file, func() { _ = file.Close() }, nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil || request.URL.User != nil {
		return nil, nil, fmt.Errorf("invalid restore source URL")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("could not read restore source URL")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("restore source returned HTTP %d", response.StatusCode)
	}
	file, err := os.CreateTemp("", "frameworks-asset-restore-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}
	if _, err = io.Copy(file, response.Body); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("could not download restore source")
	}
	return file, cleanup, nil
}

func probeAssetRestoreContainer(ctx context.Context, file, supplied string) (string, error) {
	path, err := filepath.Abs(file)
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-format_whitelist", "matroska,webm,mov,mp4,mpegts", "-show_entries", "format=format_name", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return "", fmt.Errorf("ffprobe could not identify the restore source container: %w", err)
	}
	return assetRestoreContainer(strings.TrimSpace(string(out)), supplied)
}

func assetRestoreContainer(format, source string) (string, error) {
	formats := strings.Split(format, ",")
	switch formats[0] {
	case "matroska":
		if parsed, err := url.Parse(source); err == nil && strings.HasSuffix(strings.ToLower(parsed.Path), ".webm") {
			return "webm", nil
		}
		return "mkv", nil
	case "mov":
		return "mp4", nil
	case "mpegts":
		return "ts", nil
	default:
		return "", fmt.Errorf("unsupported restore container %q", format)
	}
}

func assetRestoreDigest(file *os.File, size int64) (string, error) {
	digest := sha256.New()
	n, err := io.Copy(digest, io.NewSectionReader(file, 0, size+1))
	if err != nil || n != size {
		return "", fmt.Errorf("could not hash the expected restore source bytes")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func uploadAssetRestoreParts(ctx context.Context, file *os.File, size int64, plan *foghornpb.BeginAssetRestoreResponse) error {
	partSize := plan.GetPartSizeBytes()
	if partSize <= 0 || int64(len(plan.GetPartUrls())) != (size-1)/partSize+1 {
		return fmt.Errorf("invalid multipart upload plan from Foghorn")
	}
	uploaded := make(map[int32]bool)
	for _, number := range plan.GetUploadedParts() {
		uploaded[number] = true
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for i, raw := range plan.GetPartUrls() {
		if uploaded[int32(i+1)] { //nolint:gosec // Foghorn bounds the plan at 1000 parts
			continue
		}
		offset := partSize * int64(i)
		length := min(size-offset, partSize)
		checksum := md5.New() //nolint:gosec // S3 Content-MD5 verifies the bytes sent with this part.
		if n, err := io.Copy(checksum, io.NewSectionReader(file, offset, length)); err != nil || n != length {
			return fmt.Errorf("could not read restore part %d", i+1)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, raw, io.NewSectionReader(file, offset, length))
		if err != nil {
			return fmt.Errorf("invalid Foghorn URL for restore part %d", i+1)
		}
		request.ContentLength = length
		request.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(checksum.Sum(nil)))
		resp, err := client.Do(request)
		if err != nil {
			return fmt.Errorf("could not upload restore part %d; retry with the same source to resume", i+1)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("restore part %d returned HTTP %d; retry with the same source to resume", i+1, resp.StatusCode)
		}
	}
	return nil
}

func writeAssetRestore(w io.Writer, result *foghornpb.CompleteAssetRestoreResponse, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(result)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	_, err := fmt.Fprintf(w, "Asset %s published from backup (%d bytes)\n", result.GetArtifactHash(), result.GetSizeBytes())
	return err
}
