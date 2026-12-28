package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newAssetRetainCmd() *cobra.Command {
	var service, deadline string
	cmd := &cobra.Command{
		Use:   "retain <playback-id|chapter-id|artifact-hash|dvr-hash>",
		Short: "Protect saved media from automatic expiry until a support deadline",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			until, err := parseAssetRetentionDeadline(deadline, time.Now())
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			return withOperatorAssetCell(ctx, args[0], service, func(rpc context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				result, callErr := client.RetainAsset(rpc, &foghornpb.RetainAssetRequest{
					TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), Until: timestamppb.New(until),
				})
				if callErr != nil {
					return callErr
				}
				return writeAssetRetain(cmd.OutOrStdout(), result, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&deadline, "until", "", "required deadline in RFC3339 or YYYY-MM-DD (midnight UTC)")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	return cmd
}

func withOperatorAssetCell(ctx context.Context, identifier, service string, fn func(context.Context, *fhclient.GRPCClient, *commodorepb.AdminResolveAssetResponse) error) error {
	return withOperatorAssetCellResolver(ctx, identifier, service, func(rpc context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse, _ assetResolver) error {
		return fn(rpc, client, identity)
	})
}

// assetResolver resolves another identifier of the same platform in Commodore.
type assetResolver func(ctx context.Context, identifier string) (*commodorepb.AdminResolveAssetResponse, error)

// withOperatorAssetCellResolver is withOperatorAssetCell that also hands fn a
// resolver, for a command that acts on assets related to the one named.
func withOperatorAssetCellResolver(ctx context.Context, identifier, service string, fn func(context.Context, *fhclient.GRPCClient, *commodorepb.AdminResolveAssetResponse, assetResolver) error) error {
	cm, cfg, cleanup, err := operatorJWTCommodoreClient(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	defer cm.Close()
	jwt := cfg.Auth.JWT
	rpc, cancel := adminRPCContext(ctx, jwt)
	identity, err := cm.AdminResolveAsset(rpc, &commodorepb.AdminResolveAssetRequest{Identifier: strings.TrimSpace(identifier)})
	cancel()
	if err != nil {
		return fmt.Errorf("resolve asset in Commodore: %w", err)
	}
	if identity.GetTenantId() == "" || identity.GetArtifactHash() == "" {
		return fmt.Errorf("incomplete asset identity from Commodore")
	}
	resolver := controlplane.NewResolver(cfg)
	defer resolver.Close()
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return err
	}
	entry, err := foghornEntryForDVR(manifest, identity.GetOriginClusterId(), strings.TrimSpace(service))
	if err != nil {
		return err
	}
	client, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
	if err != nil {
		return err
	}
	defer client.Close()
	resolve := func(ctx context.Context, other string) (*commodorepb.AdminResolveAssetResponse, error) {
		rpc, cancel := adminRPCContext(ctx, operatorBearerSource(jwt)())
		defer cancel()
		resolved, resolveErr := cm.AdminResolveAsset(rpc, &commodorepb.AdminResolveAssetRequest{Identifier: other})
		if resolveErr != nil {
			return nil, fmt.Errorf("resolve %s in Commodore: %w", other, resolveErr)
		}
		return resolved, nil
	}
	return fn(withOperatorBearer(ctx, jwt), client, identity, resolve)
}

func parseAssetRetentionDeadline(raw string, now time.Time) (time.Time, error) {
	until, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		until, err = time.Parse(time.DateOnly, raw)
	}
	if err != nil || until.Year() < 1 {
		return time.Time{}, fmt.Errorf("--until requires a YYYY-MM-DD date or RFC3339 timestamp")
	}
	if !until.After(now) {
		return time.Time{}, fmt.Errorf("--until must be in the future")
	}
	return until.UTC(), nil
}

func writeAssetRetain(w io.Writer, result *foghornpb.RetainAssetResponse, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(result)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Asset %s protected from automatic expiry until %s\n", result.GetArtifactHash(), result.GetOperatorRetainUntil().AsTime().Format(time.RFC3339))
	if parent := result.GetParentDvrHash(); parent != "" {
		fmt.Fprintf(&body, "  Parent DVR %s is also protected\n", parent)
	}
	if chapters := result.GetChaptersExtended(); chapters > 0 {
		fmt.Fprintf(&body, "  Extended protection for %d existing chapters\n", chapters)
	}
	_, err := io.WriteString(w, body.String())
	return err
}
