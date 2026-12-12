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

func newAssetRefinalizeCmd() *cobra.Command {
	var service string
	cmd := &cobra.Command{
		Use:   "refinalize <chapter-id|chapter-playback-id>",
		Short: "Queue a fresh chapter finalization using the stored DVR segments",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withOperatorAssetCell(cmd.Context(), args[0], service, func(ctx context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				req, err := chapterRefinalizeRequest(identity)
				if err != nil {
					return err
				}
				result, err := client.ResetFailedDVRChapters(ctx, req)
				if err != nil {
					return err
				}
				return writeAssetRefinalize(cmd.OutOrStdout(), result, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	return cmd
}

func chapterRefinalizeRequest(identity *commodorepb.AdminResolveAssetResponse) (*foghornpb.ResetFailedDVRChaptersRequest, error) {
	if identity.GetChapterId() == "" || identity.GetDvrHash() == "" {
		return nil, fmt.Errorf("identifier must resolve to a DVR chapter")
	}
	return &foghornpb.ResetFailedDVRChaptersRequest{TenantId: identity.GetTenantId(), DvrHash: identity.GetDvrHash(),
		ChapterId: identity.GetChapterId(), RefinalizeStoredSource: true}, nil
}

func writeAssetRefinalize(w io.Writer, result *foghornpb.ResetFailedDVRChaptersResponse, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(result)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	if len(result.GetChapters()) == 0 {
		_, err := fmt.Fprintln(w, "No chapter transition was applied. Use asset inspect to check its state.")
		return err
	}
	_, err := fmt.Fprintf(w, "Queued chapter %s for finalization\n", result.GetChapters()[0].GetChapterId())
	return err
}
