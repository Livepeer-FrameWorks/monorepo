package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

func newAssetUndeleteCmd() *cobra.Command {
	var service string
	var apply bool
	cmd := &cobra.Command{
		Use:   "undelete <dvr-hash|artifact-hash|chapter-id>",
		Short: "Bring back media that retention deleted against the customer's choice",
		Long: `Bring back a recording with its chapters, a clip or an upload that retention
deleted although the customer chose to keep it longer. The media gets the
retention the customer chose, its playback IDs and its catalog entry back.

Without --apply the command only reports what it would restore. It refuses media
somebody deleted and media whose retention ended as chosen. An item whose object
is missing from storage, or has another size, is listed with its place and size:
put the original file back there and repeat the command to restore it. Repeating
is always safe and completes an interrupted run.`,
		Example: "  frameworks asset undelete 0123456789abcdef0123456789abcdef\n  frameworks asset undelete 0123456789abcdef0123456789abcdef --apply",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withOperatorAssetCell(cmd.Context(), args[0], service, func(ctx context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse) error {
				rpc, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				result, err := client.UndeleteAsset(rpc, &foghornpb.UndeleteAssetRequest{
					TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), Apply: apply,
				})
				if err != nil {
					return err
				}
				return writeAssetUndelete(cmd.OutOrStdout(), result, output == "json")
			})
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "restore the media; without it the command only reports")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	return cmd
}

func writeAssetUndelete(w io.Writer, result *foghornpb.UndeleteAssetResponse, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(result)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	var body strings.Builder
	name := result.GetArtifactType() + " " + result.GetArtifactHash()
	switch {
	case len(result.GetMedia()) == 0 && len(result.GetRefused()) > 0:
		fmt.Fprintf(&body, "%s: nothing can be restored yet\n", name)
	case len(result.GetMedia()) == 0:
		fmt.Fprintf(&body, "%s: nothing deleted by retention to bring back\n", name)
	case result.GetApplied():
		fmt.Fprintf(&body, "%s: restored %d items\n", name, len(result.GetMedia()))
	default:
		fmt.Fprintf(&body, "%s: would restore %d items (dry run, repeat with --apply)\n", name, len(result.GetMedia()))
	}
	if len(result.GetMedia()) > 0 {
		retention := "kept forever"
		if until := result.GetRetentionUntil(); until != nil {
			retention = "kept until " + until.AsTime().Format(time.RFC3339)
		}
		fmt.Fprintf(&body, "  Customer's retention: %s\n", retention)
	}
	for _, media := range result.GetMedia() {
		playback := dashIfEmpty(media.GetPlaybackId())
		if !media.GetPlaybackIdKept() {
			playback += " (new, the original is not recorded)"
		}
		fmt.Fprintf(&body, "  %-7s %s  playback %s", media.GetArtifactType(), media.GetArtifactHash(), playback)
		if media.GetChapterId() != "" {
			fmt.Fprintf(&body, "  chapter %s  %d–%d ms", media.GetChapterId(), media.GetStartMs(), media.GetEndMs())
		}
		fmt.Fprintf(&body, "  %d bytes\n", media.GetSizeBytes())
		if media.GetProcessingError() != "" {
			fmt.Fprintf(&body, "    comes back as failed, with its original: %s\n", media.GetProcessingError())
		}
	}
	for _, refused := range result.GetRefused() {
		fmt.Fprintf(&body, "  NOT RESTORED %s: %s\n", refused.GetArtifactHash(), refused.GetReason())
		if refused.GetNeedsReupload() {
			fmt.Fprintf(&body, "    expected at %s (key %q) with %d bytes\n", refused.GetObjectUrl(), refused.GetObjectKey(), refused.GetExpectedSizeBytes())
		}
	}
	_, err := io.WriteString(w, body.String())
	return err
}
