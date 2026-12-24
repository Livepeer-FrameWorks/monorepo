package cmd

import (
	"context"
	"fmt"
	"io"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

func newAssetReindexCmd() *cobra.Command {
	var service string
	var force bool
	cmd := &cobra.Command{
		Use:   "reindex <playback-id|chapter-id|artifact-hash>",
		Short: "Queue a rebuild of a missing, outdated or (with --force) mismatched media index",
		Long: `Queue a rebuild of an asset's media index from its stored media.

Without --force, an index of the current version is left alone. With --force,
the stored index stops being served and a processing node indexes the stored
media again, whatever the stored index's version: use it for an index that does
not describe its media (playback stops early, or MistServer logs that key or
part sizes do not match).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withOperatorAssetCell(cmd.Context(), args[0], service, func(ctx context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				result, err := client.ReindexAsset(ctx, assetReindexRequest(identity, force))
				if err != nil {
					return err
				}
				return writeAssetReindex(cmd.OutOrStdout(), result, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	cmd.Flags().BoolVar(&force, "force", false, "rebuild the index even when it is of the current version")
	return cmd
}

func assetReindexRequest(identity *commodorepb.AdminResolveAssetResponse, force bool) *foghornpb.ReindexAssetRequest {
	return &foghornpb.ReindexAssetRequest{TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), Force: force}
}

func writeAssetReindex(w io.Writer, result *foghornpb.ReindexAssetResponse, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(result)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	_, err := fmt.Fprintf(w, "Asset %s  index %s  required version %d\n", result.GetArtifactHash(), result.GetStatus(), result.GetRequiredIndexVersion())
	return err
}
