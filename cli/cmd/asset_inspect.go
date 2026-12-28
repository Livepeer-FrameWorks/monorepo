package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

type assetInspectSource struct {
	resolve  func(context.Context, *commodorepb.AdminResolveAssetRequest) (*commodorepb.AdminResolveAssetResponse, error)
	manifest func(context.Context) (*inventory.Manifest, error)
	inspect  func(context.Context, string, *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error)
}

func newAssetCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "asset", Short: "Inspect and diagnose stored media"}
	cmd.AddCommand(newAssetInspectCmd(), newAssetProbeCmd(), newAssetRetainCmd(), newAssetShareCmd(), newAssetRefinalizeCmd(), newAssetReindexCmd())
	cmd.AddCommand(newAssetRestoreCmd(), newAssetUndeleteCmd(), newAssetRestoreSegmentsCmd())
	return cmd
}

func newAssetInspectCmd() *cobra.Command {
	var service string
	cmd := &cobra.Command{
		Use:   "inspect <playback-id|chapter-id|artifact-hash|dvr-hash>",
		Short: "Show a media asset's catalog, storage, and edge inventory",
		Long: `Resolve a media identifier in Commodore and query the owning Foghorn cell.
Storage inventory is collected by Foghorn from the artifact's recorded backend.
A deleted asset is found by its artifact hash or chapter ID; the report then says
why it was deleted and whether its objects are still in storage.
Requires a platform-operator login and records the diagnostic access.`,
		Example: "  frameworks asset inspect SROBdwEfprlLxtuX --output json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			id := strings.TrimSpace(args[0])
			if id == "" {
				return fmt.Errorf("asset identifier is required")
			}
			cm, cfg, cleanup, err := operatorJWTCommodoreClient(ctx)
			if err != nil {
				return err
			}
			defer cleanup()
			defer cm.Close()
			auditCtx, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
			err = cm.AdminRecordDiagnosticRead(auditCtx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "asset-inspect", TargetId: id, Service: service})
			cancel()
			if err != nil {
				return diagnosticAccessError("asset-inspect", err)
			}
			resolver := controlplane.NewResolver(cfg)
			defer resolver.Close()
			var fh *fhclient.GRPCClient
			defer func() {
				if fh != nil {
					_ = fh.Close()
				}
			}()
			src := assetInspectSource{resolve: cm.AdminResolveAsset, manifest: resolver.Manifest}
			src.inspect = func(ctx context.Context, entry string, req *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error) {
				if fh == nil {
					client, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
					if err != nil {
						return nil, err
					}
					fh = client
				}
				return fh.InspectAsset(ctx, req)
			}
			return runAssetInspect(ctx, cmd.OutOrStdout(), src, cfg.Auth.JWT, id, service, output == "json")
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	return cmd
}

func runAssetInspect(ctx context.Context, w io.Writer, src assetInspectSource, jwt, id, service string, outputJSON bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	rctx, cancel := adminRPCContext(ctx, jwt)
	identity, err := src.resolve(rctx, &commodorepb.AdminResolveAssetRequest{Identifier: id})
	cancel()
	if err != nil {
		return fmt.Errorf("resolve asset in Commodore: %w", err)
	}
	if identity.GetTenantId() == "" || identity.GetArtifactHash() == "" {
		return fmt.Errorf("incomplete asset identity from Commodore")
	}
	manifest, err := src.manifest(ctx)
	if err != nil {
		return err
	}
	entry, err := foghornEntryForDVR(manifest, identity.GetOriginClusterId(), strings.TrimSpace(service))
	if err != nil {
		return err
	}
	report, err := collectAssetInventory(ctx, src, jwt, entry, identity)
	if err != nil {
		return fmt.Errorf("inspect asset on %s: %w", foghornEntryLabel(entry), err)
	}
	return writeAssetInspect(w, entry, identity, report, outputJSON)
}

func collectAssetInventory(ctx context.Context, src assetInspectSource, jwt, entry string, identity *commodorepb.AdminResolveAssetResponse) (*foghornpb.InspectAssetResponse, error) {
	seen := make(map[string]bool)
	var report *foghornpb.InspectAssetResponse
	for cursor := ""; ; {
		req := &foghornpb.InspectAssetRequest{
			TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(),
			ChapterId: identity.GetChapterId(), ObjectCursor: cursor,
		}
		ictx, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
		page, err := src.inspect(withOperatorBearer(ictx, jwt), entry, req)
		cancel()
		if err != nil {
			return nil, err
		}
		if page.GetTenantId() != req.GetTenantId() || page.GetArtifactHash() != req.GetArtifactHash() {
			return nil, fmt.Errorf("unexpected asset identity from Foghorn")
		}
		if report == nil {
			report = page
		} else {
			if page.GetObjectPrefix() != report.GetObjectPrefix() || page.GetInventoryStatus() != report.GetInventoryStatus() ||
				page.GetActiveObjectKey() != report.GetActiveObjectKey() || page.GetActiveDtshKey() != report.GetActiveDtshKey() {
				return nil, fmt.Errorf("storage inventory changed during inspection")
			}
			report.Objects = append(report.Objects, page.GetObjects()...)
		}
		cursor = page.GetNextObjectCursor()
		if cursor == "" {
			report.NextObjectCursor = ""
			return report, nil
		}
		if seen[cursor] {
			return nil, fmt.Errorf("storage inventory pagination did not advance")
		}
		seen[cursor] = true
	}
}

func writeAssetInspect(w io.Writer, entry string, identity *commodorepb.AdminResolveAssetResponse, report *foghornpb.InspectAssetResponse, outputJSON bool) error {
	if outputJSON {
		marshal := protojson.MarshalOptions{UseProtoNames: true}
		catalog, err := marshal.Marshal(identity)
		if err != nil {
			return err
		}
		asset, err := marshal.Marshal(report)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			FoghornService string          `json:"foghorn_service"`
			Identity       json.RawMessage `json:"identity"`
			Asset          json.RawMessage `json:"asset"`
		}{foghornEntryLabel(entry), catalog, asset})
	}
	var body strings.Builder
	fmt.Fprintf(&body, "%s %s  tenant=%s  service=%s\n", report.GetArtifactType(), report.GetArtifactHash(), report.GetTenantId(), foghornEntryLabel(entry))
	fmt.Fprintf(&body, "  Playback %s  DVR %s  Chapter %s\n", dashIfEmpty(identity.GetPlaybackId()), dashIfEmpty(report.GetDvrHash()), dashIfEmpty(identity.GetChapterId()))
	fmt.Fprintf(&body, "  Stream %s  Origin %s  Storage %s\n", dashIfEmpty(report.GetStreamId()), dashIfEmpty(report.GetOriginClusterId()), dashIfEmpty(report.GetStorageClusterId()))
	fmt.Fprintf(&body, "  Status %s  Sync %s\n", dashIfEmpty(report.GetStatus()), dashIfEmpty(report.GetSyncStatus()))
	if at := report.GetDeletedAt(); at != nil {
		cause := map[string]string{"retention": "by retention", "other": "on request"}[report.GetDeletionCause()]
		if cause == "" {
			cause = "for an unknown reason, bytes stay (nothing shows whether retention or a request deleted it)"
		}
		fmt.Fprintf(&body, "  DELETED %s %s", at.AsTime().Format("2006-01-02T15:04:05Z07:00"), cause)
		if report.GetDeletionCause() == "retention" {
			verdict := report.GetPurgeVerdict()
			if verdict == "" {
				verdict = "stay until the customer's retention choice is checked"
			}
			fmt.Fprintf(&body, ", bytes %s (bring back: frameworks asset undelete %s)", verdict, report.GetArtifactHash())
		}
		fmt.Fprintln(&body)
	}
	for _, head := range report.GetObjectHeads() {
		state := "MISSING"
		switch {
		case head.GetError() != "":
			state = "unknown (" + head.GetError() + ")"
		case head.GetExists():
			state = fmt.Sprintf("present %d bytes", head.GetSizeBytes())
		}
		fmt.Fprintf(&body, "    %s %-8s %s  %q\n", head.GetArtifactHash(), head.GetRole(), state, head.GetKey())
	}
	if report.GetSyncError() != "" {
		fmt.Fprintf(&body, "  Sync error %q  attempts %d  last %s\n", report.GetSyncError(), report.GetSyncFailureCount(), formatOptionalTime(report.GetLastSyncAttempt()))
	}
	fmt.Fprintf(&body, "  Media %q  Index %q\n", report.GetActiveObjectKey(), report.GetActiveDtshKey())
	if report.SizeBytes != nil {
		fmt.Fprintf(&body, "  Size %d bytes\n", report.GetSizeBytes())
	}
	if report.DurationMs != nil {
		fmt.Fprintf(&body, "  Duration %d ms\n", report.GetDurationMs())
	}
	if report.IndexVersion != nil {
		fmt.Fprintf(&body, "  Index version %d\n", report.GetIndexVersion())
	}
	if report.IndexEndMs != nil {
		fmt.Fprintf(&body, "  Index ends at %d ms\n", report.GetIndexEndMs())
	}
	if report.GetIndexProblem() != "" {
		fmt.Fprintf(&body, "  INDEX PROBLEM: %s (rebuild: frameworks asset reindex <id> --force)\n", report.GetIndexProblem())
	}
	if r := report.GetOperatorRestore(); r != nil {
		fmt.Fprintf(&body, "  Operator restore %s by %s: %d bytes, %d ms (replaced %d ms)\n", r.GetCommittedAt().AsTime().Format("2006-01-02T15:04:05Z07:00"),
			dashIfEmpty(r.GetOperatorId()), r.GetSizeBytes(), r.GetRestoredDurationMs(), r.GetReplacedDurationMs())
	}
	if until := report.GetRetentionUntil(); until != nil {
		fmt.Fprintf(&body, "  Retention until %s\n", until.AsTime().Format("2006-01-02T15:04:05Z07:00"))
	}
	if until := report.GetOperatorRetainUntil(); until != nil {
		fmt.Fprintf(&body, "  Operator retention until %s\n", until.AsTime().Format("2006-01-02T15:04:05Z07:00"))
	}
	fmt.Fprintf(&body, "  Cached on %s\n", dashIfEmpty(strings.Join(report.GetCachedNodes(), ", ")))
	for _, node := range report.GetNodeCopies() {
		size, state := "size unknown", "partial"
		if node.GetSizeBytes() > 0 {
			size = fmt.Sprintf("%d bytes", node.GetSizeBytes())
		}
		if node.GetComplete() {
			state = "complete"
		}
		mark := ""
		if node.GetSizeBytes() > 0 && report.SizeBytes != nil && node.GetSizeBytes() != report.GetSizeBytes() {
			mark = "  (another version than the stored media)"
		}
		fmt.Fprintf(&body, "  Node copy %s %s %s%s\n", node.GetNodeId(), size, state, mark)
	}
	for _, cache := range report.GetRelayCaches() {
		mark := ""
		if cache.GetTotalSizeBytes() > 0 && report.SizeBytes != nil && cache.GetTotalSizeBytes() != report.GetSizeBytes() {
			mark = "  (another version than the stored media)"
		}
		fmt.Fprintf(&body, "  Relay cache %s %d of %d bytes%s\n", cache.GetNodeId(), cache.GetCachedBytes(), cache.GetTotalSizeBytes(), mark)
	}
	for _, drop := range report.GetVersionDrops() {
		line := fmt.Sprintf("  Drop %s %s for %d bytes, told %d times", drop.GetNodeId(), drop.GetOutcome(), drop.GetCurrentSizeBytes(), drop.GetTellCount())
		if drop.GetReason() != "" {
			line += ": " + drop.GetReason()
		}
		if !drop.GetNodeOnline() {
			line += " (offline)"
		}
		fmt.Fprintln(&body, line)
	}
	for _, chapter := range report.GetChapters() {
		fmt.Fprintf(&body, "  Chapter %s  %s  playback=%s  artifact=%s  %d–%d ms\n", chapter.GetChapterId(), chapter.GetState(), dashIfEmpty(chapter.GetPlaybackId()), dashIfEmpty(chapter.GetPlaybackArtifactHash()), chapter.GetStartMs(), chapter.GetEndMs())
	}
	if report.GetChaptersTruncated() {
		fmt.Fprintln(&body, "  Chapter list truncated at 1000 entries")
	}
	fmt.Fprintf(&body, "  Storage inventory %s  prefix=%q  objects=%d\n", report.GetInventoryStatus(), report.GetObjectPrefix(), len(report.GetObjects()))
	orphans, orphanBytes := 0, int64(0)
	for _, object := range report.GetObjects() {
		fmt.Fprintf(&body, "    %-12s %12d bytes  %q\n", object.GetRole(), object.GetSizeBytes(), object.GetKey())
		if object.GetRole() == "orphan" {
			orphans++
			orphanBytes += object.GetSizeBytes()
		}
	}
	if orphans > 0 {
		// Inspection only reads: an orphan is neither referenced nor queued for cleanup, so it stays until the asset is deleted.
		fmt.Fprintf(&body, "  Orphaned attempt copies %d  %d bytes  (not referenced or queued; freed when the asset is deleted)\n", orphans, orphanBytes)
	}
	_, err := io.WriteString(w, body.String())
	return err
}
