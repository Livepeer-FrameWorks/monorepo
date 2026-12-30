package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	commodore "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

const dvrDiagnoseRPCTimeout = 30 * time.Second

// dvrRefinalizeRPCTimeout covers Foghorn's wait for the recording's pending
// uploads before it settles the recording.
const dvrRefinalizeRPCTimeout = 4 * time.Minute

// dvrDiagnosisSource is what `cluster diagnose dvr` reads: Commodore's DVR
// registry, the manifest that names each cell's Foghorn entry, and the
// DiagnoseDVR and RefinalizeDVR RPCs of one entry. An empty entry is the
// context's single Foghorn endpoint (local access).
type dvrDiagnosisSource interface {
	ResolveDVRHash(ctx context.Context, dvrHash string) (*commodorepb.ResolveDVRHashResponse, error)
	Manifest(ctx context.Context) (*inventory.Manifest, error)
	DiagnoseDVR(ctx context.Context, entry, dvrHash string) (*foghornpb.DiagnoseDVRResponse, error)
	RefinalizeDVR(ctx context.Context, entry, dvrHash string) (*foghornpb.RefinalizeDVRResponse, error)
	ResetFailedDVRChapters(ctx context.Context, entry string, req *foghornpb.ResetFailedDVRChaptersRequest) (*foghornpb.ResetFailedDVRChaptersResponse, error)
}

// dvrRepair is the repair `cluster diagnose dvr` runs before its report.
type dvrRepair struct {
	Refinalize          bool
	ResetFailedChapters bool
	// ChapterID limits ResetFailedChapters to one chapter.
	ChapterID string
}

func newClusterDiagnoseDVRCmd() *cobra.Command {
	var service string
	var repair dvrRepair
	cmd := &cobra.Command{
		Use:   "dvr <dvr-hash>",
		Short: "Show a DVR recording's segments, chapters, and finalize queue on its cell",
		Long: `Show one DVR recording as its origin cell's Foghorn sees it: lifecycle and
storage state, the segment ledger (count, media range, gaps), every chapter's
finalization state (attempts, last failure, finalize job ID), and the chapters
waiting in the finalize queue.

--refinalize first finalizes again a recording that failed with "no playable
segments" whose node has since uploaded its segments (for example after the
node reconnected): the recording completes from its segment ledger and its
chapters are queued for finalization, then the report shows the result. It
also completes a partial recording whose lost segments are all uploaded now and
queues its chapters that failed for missing source. Any other recording is
refused unchanged. Foghorn also does this on its own when such an upload
arrives.

--reset-failed-chapters first sends the recording's chapters that ended in
failed_permanent or failed_source_missing back to the finalize queue with a
fresh budget of finalize attempts, and their failed playback videos back to
finalizing; --chapter limits it to one chapter. Run it once the cause is fixed.
A chapter whose source segments are gone fails again as failed_source_missing.
Finalize job IDs keep counting up from the last attempt.

Commodore resolves the hash to its tenant and origin cluster; the manifest
Foghorn entry whose clusters include it serves the request. --service names
the entry instead. A recording Commodore no longer lists (its deletion was
projected, or its catalog row is gone) is read from the --service entry
alone, so a deleted Foghorn row that still holds storage is visible; the
repairs need the Commodore record. Requires a platform-operator login; every --refinalize and
--reset-failed-chapters is recorded in Commodore's operator audit log first,
and does not run when the record cannot be written.`,
		Example: `  frameworks cluster diagnose dvr 5f0c2a9e8b7d4c1e9a3b6d2f7e8c1a4b
  frameworks cluster diagnose dvr 5f0c2a9e8b7d4c1e9a3b6d2f7e8c1a4b --service foghorn-eu --output json
  frameworks cluster diagnose dvr 5f0c2a9e8b7d4c1e9a3b6d2f7e8c1a4b --refinalize
  frameworks cluster diagnose dvr 5f0c2a9e8b7d4c1e9a3b6d2f7e8c1a4b --reset-failed-chapters --chapter 0d4f6e1a9b2c7d3e8f5a0b6c1d7e2f9a`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if repair.ChapterID != "" && !repair.ResetFailedChapters {
				return errors.New("--chapter is used with --reset-failed-chapters")
			}
			switch {
			case repair.Refinalize:
				if err := recordDiagnosticRead(cmd.Context(), "dvr-refinalize", args[0], service); err != nil {
					return err
				}
			case repair.ResetFailedChapters:
				target := args[0]
				if repair.ChapterID != "" {
					target += "/" + repair.ChapterID
				}
				if err := recordDiagnosticRead(cmd.Context(), "dvr-chapter-reset", target, service); err != nil {
					return err
				}
			default:
				if err := recordDiagnosticRead(cmd.Context(), "dvr", args[0], service); err != nil {
					if !errors.Is(err, errDiagnosticAuditUnsupported) {
						return err
					}
					ux.Warn(cmd.ErrOrStderr(), "Commodore does not support diagnostic access records; continuing the authorized DVR read")
				}
			}
			ctxCfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			src := &liveDVRDiagnosisSource{ctxCfg: ctxCfg, resolver: controlplane.NewResolver(ctxCfg)}
			defer src.resolver.Close()
			return runDVRDiagnose(cmd.Context(), cmd.OutOrStdout(), src, ctxCfg.Auth.JWT, args[0], service, output == "json", repair)
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query (e.g. foghorn-eu)")
	cmd.Flags().BoolVar(&repair.Refinalize, "refinalize", false, `finalize again a recording that failed with "no playable segments" and now has uploaded segments, or complete a partial recording whose lost segments are uploaded`)
	cmd.Flags().BoolVar(&repair.ResetFailedChapters, "reset-failed-chapters", false, "send the recording's failed_permanent and failed_source_missing chapters back to the finalize queue")
	cmd.Flags().StringVar(&repair.ChapterID, "chapter", "", "with --reset-failed-chapters, reset only this chapter ID")
	cmd.MarkFlagsMutuallyExclusive("refinalize", "reset-failed-chapters")
	return cmd
}

func runDVRDiagnose(ctx context.Context, w io.Writer, src dvrDiagnosisSource, jwt, dvrHash, service string, outputJSON bool, repair dvrRepair) error {
	dvrHash = strings.TrimSpace(dvrHash)
	service = strings.TrimSpace(service)
	if dvrHash == "" {
		return fmt.Errorf("DVR hash is required")
	}
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}

	// ResolveDVRHash is an internal Commodore read; it runs under the manifest
	// service token, while DiagnoseDVR below carries the operator's session.
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	resolved, err := src.ResolveDVRHash(rctx, dvrHash)
	cancel()
	if err != nil {
		return fmt.Errorf("resolve DVR hash in Commodore: %w", err)
	}
	if !resolved.GetFound() {
		if service == "" || repair.Refinalize || repair.ResetFailedChapters {
			return fmt.Errorf("commodore has no DVR recording with hash %s (pass --service to read the Foghorn row of a deleted recording)", dvrHash)
		}
		resolved = nil
	}

	manifest, err := src.Manifest(ctx)
	if err != nil {
		return err
	}
	entry, err := foghornEntryForDVR(manifest, resolved.GetOriginClusterId(), service)
	if err != nil {
		return err
	}

	var refinalized *foghornpb.RefinalizeDVRResponse
	if repair.Refinalize {
		fctx, fcancel := adminRPCContextTimeout(ctx, jwt, dvrRefinalizeRPCTimeout)
		refinalized, err = src.RefinalizeDVR(withOperatorBearer(fctx, jwt), entry, dvrHash)
		fcancel()
		if err != nil {
			return fmt.Errorf("refinalize DVR on %s: %w", foghornEntryLabel(entry), err)
		}
	}
	var reset *foghornpb.ResetFailedDVRChaptersResponse
	if repair.ResetFailedChapters {
		if resolved.GetTenantId() == "" {
			return fmt.Errorf("commodore records no tenant for DVR %s", dvrHash)
		}
		rsctx, rscancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
		reset, err = src.ResetFailedDVRChapters(withOperatorBearer(rsctx, jwt), entry, &foghornpb.ResetFailedDVRChaptersRequest{
			TenantId: resolved.GetTenantId(), DvrHash: dvrHash, ChapterId: strings.TrimSpace(repair.ChapterID),
		})
		rscancel()
		if err != nil {
			return fmt.Errorf("reset failed chapters on %s: %w", foghornEntryLabel(entry), err)
		}
	}

	// A repair is reported before the recording is read again: it is applied
	// even when that read fails.
	if !outputJSON {
		writeDVRRepairOutcome(w, refinalized, reset)
	}
	dctx, dcancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
	defer dcancel()
	diagnosis, err := src.DiagnoseDVR(withOperatorBearer(dctx, jwt), entry, dvrHash)
	if err != nil {
		if refinalized != nil || reset != nil {
			return fmt.Errorf("the repair was applied; reading DVR %s afterwards on %s failed: %w", dvrHash, foghornEntryLabel(entry), err)
		}
		return fmt.Errorf("diagnose DVR on %s: %w", foghornEntryLabel(entry), err)
	}

	if outputJSON {
		body, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(diagnosis)
		if err != nil {
			return err
		}
		var refinalizedBody, resetBody json.RawMessage
		if refinalized != nil {
			if refinalizedBody, err = (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(refinalized); err != nil {
				return err
			}
		}
		if reset != nil {
			if resetBody, err = (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(reset); err != nil {
				return err
			}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			DVRHash         string          `json:"dvr_hash"`
			TenantID        string          `json:"tenant_id"`
			OriginClusterID string          `json:"origin_cluster_id"`
			FoghornService  string          `json:"foghorn_service"`
			Refinalized     json.RawMessage `json:"refinalized,omitempty"`
			ResetChapters   json.RawMessage `json:"reset_failed_chapters,omitempty"`
			Diagnosis       json.RawMessage `json:"diagnosis"`
			CatalogFound    bool            `json:"catalog_found"`
		}{dvrHash, dvrDiagnosisTenant(resolved, diagnosis), dvrDiagnosisOrigin(resolved, diagnosis), entry, refinalizedBody, resetBody, body, resolved != nil})
	}
	renderDVRDiagnosis(w, resolved, entry, diagnosis)
	return nil
}

// dvrDiagnosisTenant names the recording's tenant: Commodore's record when it
// has one, else the Foghorn row's.
func dvrDiagnosisTenant(resolved *commodorepb.ResolveDVRHashResponse, d *foghornpb.DiagnoseDVRResponse) string {
	if resolved != nil {
		return resolved.GetTenantId()
	}
	return d.GetRecording().GetTenantId()
}

func dvrDiagnosisOrigin(resolved *commodorepb.ResolveDVRHashResponse, d *foghornpb.DiagnoseDVRResponse) string {
	if resolved != nil {
		return resolved.GetOriginClusterId()
	}
	return d.GetRecording().GetOriginClusterId()
}

func writeDVRRepairOutcome(w io.Writer, refinalized *foghornpb.RefinalizeDVRResponse, reset *foghornpb.ResetFailedDVRChaptersResponse) {
	if refinalized != nil {
		ux.Success(w, fmt.Sprintf("Refinalized: status=%s uploaded_segments=%d lost_segments=%d",
			refinalized.GetStatus(), refinalized.GetUploadedSegments(), refinalized.GetLostSegments()))
	}
	if reset != nil {
		if len(reset.GetChapters()) == 0 {
			ux.Warn(w, "Reset failed chapters: no chapter in failed_permanent or failed_source_missing matched; nothing was reset")
		} else {
			ids := make([]string, 0, len(reset.GetChapters()))
			for _, c := range reset.GetChapters() {
				ids = append(ids, fmt.Sprintf("%s (attempts=%d)", c.GetChapterId(), c.GetFinalizeAttempts()))
			}
			ux.Success(w, fmt.Sprintf("Reset %d failed chapter(s) to the finalize queue: %s", len(ids), strings.Join(ids, ", ")))
		}
	}
}

// foghornEntryForDVR picks the manifest Foghorn entry that serves the origin
// cluster. A nil manifest (local access) has one Foghorn endpoint and returns
// the empty entry. An explicit service must be an enabled Foghorn entry.
func foghornEntryForDVR(manifest *inventory.Manifest, originClusterID, service string) (string, error) {
	if manifest == nil {
		return service, nil
	}
	var entries, unassigned, serving []string
	for name, svc := range manifest.Services {
		if !svc.Enabled || !serviceDeployMatches(name, svc, "foghorn") {
			continue
		}
		entries = append(entries, name)
		switch {
		case svc.Cluster == "" && len(svc.Clusters) == 0:
			unassigned = append(unassigned, name)
		case originClusterID != "" && diagnosticServiceServesTarget(manifest, svc, originClusterID):
			serving = append(serving, name)
		}
	}
	sort.Strings(entries)
	sort.Strings(unassigned)
	sort.Strings(serving)
	if service != "" {
		if !slices.Contains(entries, service) {
			return "", fmt.Errorf("--service %q is not an enabled Foghorn entry in the manifest (entries: %s)", service, strings.Join(entries, ", "))
		}
		return service, nil
	}
	switch {
	case len(serving) == 1:
		return serving[0], nil
	case len(serving) > 1:
		return "", fmt.Errorf("foghorn entries %s all serve cluster %q; pass --service", strings.Join(serving, ", "), originClusterID)
	case len(entries) == 1 && len(unassigned) == 1:
		return unassigned[0], nil
	case originClusterID == "":
		return "", fmt.Errorf("commodore records no origin cluster for this resource; pass --service (entries: %s)", strings.Join(entries, ", "))
	default:
		return "", fmt.Errorf("no manifest Foghorn entry lists cluster %q in its clusters; pass --service (entries: %s)", originClusterID, strings.Join(entries, ", "))
	}
}

// chapterIndexState renders whether a chapter's .dtsh index is stored, with
// its format version when known, and the state of its last sync attempt. An
// unset playback_dtsh_synced is "unreported": the Foghorn predates the field
// or holds no row for the playback artifact, so the index state is unknown.
func chapterIndexState(c *foghornpb.DVRChapterDiagnosis) string {
	if c.PlaybackDtshSynced == nil {
		return "unreported"
	}
	state := "missing"
	if c.GetPlaybackDtshSynced() {
		state = "stored"
		if c.PlaybackDtshVersion != nil {
			state += fmt.Sprintf("(v%d)", c.GetPlaybackDtshVersion())
		}
	}
	if c.GetPlaybackDtshStatus() != "" {
		state += "/" + c.GetPlaybackDtshStatus()
	}
	return state
}

func foghornEntryLabel(entry string) string {
	if entry == "" {
		return "foghorn"
	}
	return entry
}

func renderDVRDiagnosis(w io.Writer, resolved *commodorepb.ResolveDVRHashResponse, entry string, d *foghornpb.DiagnoseDVRResponse) {
	rec := d.GetRecording()
	ux.Heading(w, fmt.Sprintf("DVR %s on %s", rec.GetDvrHash(), foghornEntryLabel(entry)))
	if resolved == nil {
		_, _ = fmt.Fprintln(w, "  commodore: no catalog record; this is the Foghorn row alone")
	}
	origin := dvrDiagnosisOrigin(resolved, d)
	if origin == "" {
		origin = "-"
	}
	_, _ = fmt.Fprintf(w, "  tenant=%s stream=%s origin_cluster=%s\n", dvrDiagnosisTenant(resolved, d), rec.GetStreamInternalName(), origin)
	_, _ = fmt.Fprintf(w, "  status=%s", rec.GetStatus())
	if rec.GetErrorMessage() != "" {
		_, _ = fmt.Fprintf(w, " error=%q", rec.GetErrorMessage())
	}
	_, _ = fmt.Fprintf(w, " started=%s ended=%s duration=%ds\n", formatOptionalTime(rec.GetStartedAt()), formatOptionalTime(rec.GetEndedAt()), rec.GetDurationSeconds())
	_, _ = fmt.Fprintf(w, "  storage=%s sync=%s failures=%d last_attempt=%s", rec.GetStorageLocation(), rec.GetSyncStatus(), rec.GetSyncFailureCount(), formatOptionalTime(rec.GetLastSyncAttempt()))
	if rec.GetSyncNodeId() != "" {
		_, _ = fmt.Fprintf(w, " node=%s", rec.GetSyncNodeId())
	}
	if rec.GetSyncError() != "" {
		_, _ = fmt.Fprintf(w, " sync_error=%q", rec.GetSyncError())
	}
	_, _ = fmt.Fprintln(w)
	// A recording has no media file or .dtsh index of its own; each chapter's
	// index state is listed with the chapter.
	_, _ = fmt.Fprintf(w, "  frozen=%s size=%d\n", formatOptionalTime(rec.GetFrozenAt()), rec.GetSizeBytes())
	_, _ = fmt.Fprintf(w, "  retention_until=%s chapter_mode=%s interval=%ds backfill_complete=%t", formatOptionalTime(rec.GetRetentionUntil()), dashIfEmpty(rec.GetChapterMode()), rec.GetChapterIntervalSeconds(), rec.GetChapterBackfillComplete())
	if rec.GetStartDispatchState() != "" {
		_, _ = fmt.Fprintf(w, " start_dispatch=%s", rec.GetStartDispatchState())
	}
	_, _ = fmt.Fprintln(w)

	seg := d.GetSegments()
	_, _ = fmt.Fprintf(w, "\nSegments: %d, media %d-%d ms, %d ms recorded, %d bytes\n", seg.GetCount(), seg.GetFirstMediaStartMs(), seg.GetLastMediaEndMs(), seg.GetTotalDurationMs(), seg.GetTotalSizeBytes())
	if len(seg.GetByStatus()) > 0 {
		parts := make([]string, 0, len(seg.GetByStatus()))
		for _, s := range seg.GetByStatus() {
			parts = append(parts, fmt.Sprintf("%s=%d", s.GetStatus(), s.GetCount()))
		}
		_, _ = fmt.Fprintf(w, "  by status: %s\n", strings.Join(parts, " "))
	}
	if seg.GetGapCount() > 0 {
		_, _ = fmt.Fprintf(w, "  gaps: %d", seg.GetGapCount())
		if int64(len(seg.GetGaps())) < seg.GetGapCount() {
			_, _ = fmt.Fprintf(w, " (first %d shown)", len(seg.GetGaps()))
		}
		_, _ = fmt.Fprintln(w)
		for _, g := range seg.GetGaps() {
			_, _ = fmt.Fprintf(w, "    %d-%d ms (%d ms) before sequence %d\n", g.GetStartMs(), g.GetEndMs(), g.GetEndMs()-g.GetStartMs(), g.GetNextSequence())
		}
	} else {
		_, _ = fmt.Fprintln(w, "  gaps: none")
	}

	_, _ = fmt.Fprintf(w, "\nChapters (%d)\n", len(d.GetChapters()))
	for _, c := range d.GetChapters() {
		_, _ = fmt.Fprintf(w, "  - %s state=%s [%d,%d) attempts=%d", c.GetChapterId(), c.GetState(), c.GetStartMs(), c.GetEndMs(), c.GetFinalizeAttempts())
		if c.GetFinalizeJobId() != "" {
			_, _ = fmt.Fprintf(w, " job=%s", c.GetFinalizeJobId())
		}
		if c.GetFinalizeNodeId() != "" {
			_, _ = fmt.Fprintf(w, " node=%s", c.GetFinalizeNodeId())
		}
		if c.GetLastFailureReason() != "" {
			_, _ = fmt.Fprintf(w, " last_failure=%q", c.GetLastFailureReason())
		}
		if c.GetPlaybackArtifactHash() != "" {
			_, _ = fmt.Fprintf(w, " artifact=%s sync=%s index=%s", c.GetPlaybackArtifactHash(), dashIfEmpty(c.GetPlaybackSyncStatus()), chapterIndexState(c))
			if c.GetPlaybackSyncError() != "" {
				_, _ = fmt.Fprintf(w, " sync_error=%q", c.GetPlaybackSyncError())
			}
		}
		if c.ActualMediaStartMs != nil && c.ActualMediaEndMs != nil {
			_, _ = fmt.Fprintf(w, " media=[%d,%d)", c.GetActualMediaStartMs(), c.GetActualMediaEndMs())
		}
		if left := c.GetLeftOutSegments(); len(left) > 0 {
			sequences := make([]string, 0, len(left))
			for _, seg := range left {
				sequences = append(sequences, fmt.Sprintf("%d(%s)", seg.GetSequence(), seg.GetStatus()))
			}
			if more := c.GetLeftOutCount() - int64(len(left)); more > 0 {
				sequences = append(sequences, fmt.Sprintf("+%d more", more))
			}
			_, _ = fmt.Fprintf(w, " left_out=%s", strings.Join(sequences, ","))
		}
		_, _ = fmt.Fprintln(w)
		if c.GetSpliceReason() != "" {
			_, _ = fmt.Fprintf(w, "    lacks %d stored segments only a splice adds (asset restore-segments): %s\n", len(c.GetSpliceSegments()), c.GetSpliceReason())
		}
		if c.GetUnrecordedRestore() != "" {
			_, _ = fmt.Fprintf(w, "    holds no segment on record until asset restore-segments records what its restored media holds; reclaim keeps every copy: %s\n", c.GetUnrecordedRestore())
		}
	}

	_, _ = fmt.Fprintf(w, "\nFinalize queue (%d)\n", len(d.GetPendingFinalize()))
	for _, p := range d.GetPendingFinalize() {
		_, _ = fmt.Fprintf(w, "  - %s state=%s attempts=%d queued=%s started=%s", p.GetChapterId(), p.GetState(), p.GetFinalizeAttempts(), formatOptionalTime(p.GetQueuedAt()), formatOptionalTime(p.GetFinalizeStartedAt()))
		if p.GetFinalizeJobId() != "" {
			_, _ = fmt.Fprintf(w, " job=%s", p.GetFinalizeJobId())
		}
		if p.GetFinalizeNodeId() != "" {
			_, _ = fmt.Fprintf(w, " node=%s", p.GetFinalizeNodeId())
		}
		if p.GetLastFailureReason() != "" {
			_, _ = fmt.Fprintf(w, " last_failure=%q", p.GetLastFailureReason())
		}
		_, _ = fmt.Fprintln(w)
	}
}

// liveDVRDiagnosisSource dials Commodore and the chosen Foghorn entry through
// one resolver, so both share the context's SSH session.
type liveDVRDiagnosisSource struct {
	ctxCfg   fwcfg.Context
	resolver *controlplane.Resolver
}

func (s *liveDVRDiagnosisSource) ResolveDVRHash(ctx context.Context, dvrHash string) (*commodorepb.ResolveDVRHashResponse, error) {
	ep, err := s.resolver.ResolveGRPC(ctx, "commodore")
	if err != nil {
		return nil, err
	}
	cli, err := commodore.NewGRPCClient(commodore.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       15 * time.Second,
		Logger:        logging.NewLogger(),
		ServiceToken:  s.ctxCfg.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Commodore gRPC: %w", err)
	}
	defer func() { _ = cli.Close() }()
	return cli.ResolveDVRHash(ctx, dvrHash)
}

func (s *liveDVRDiagnosisSource) Manifest(ctx context.Context) (*inventory.Manifest, error) {
	return s.resolver.Manifest(ctx)
}

func (s *liveDVRDiagnosisSource) DiagnoseDVR(ctx context.Context, entry, dvrHash string) (*foghornpb.DiagnoseDVRResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.DiagnoseDVR(ctx, dvrHash)
}

func (s *liveDVRDiagnosisSource) RefinalizeDVR(ctx context.Context, entry, dvrHash string) (*foghornpb.RefinalizeDVRResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.RefinalizeDVR(ctx, dvrHash)
}

func (s *liveDVRDiagnosisSource) ResetFailedDVRChapters(ctx context.Context, entry string, req *foghornpb.ResetFailedDVRChaptersRequest) (*foghornpb.ResetFailedDVRChaptersResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.ResetFailedDVRChapters(ctx, req)
}

func (s *liveDVRDiagnosisSource) foghornClient(ctx context.Context, entry string) (*fhclient.GRPCClient, error) {
	return diagnosticFoghornClient(ctx, s.resolver, s.ctxCfg, entry)
}

func diagnosticFoghornClient(ctx context.Context, resolver *controlplane.Resolver, cfg fwcfg.Context, entry string) (*fhclient.GRPCClient, error) {
	var ep controlplane.Endpoint
	var err error
	if entry == "" {
		ep, err = resolver.ResolveGRPC(ctx, "foghorn")
	} else {
		ep, err = resolver.ResolveGRPCEntry(ctx, "foghorn", entry)
	}
	if err != nil {
		return nil, err
	}
	return fhclient.NewGRPCClient(adminFoghornGRPCConfig(ep, cfg))
}

// A signed authority names a cell; stream and node claims name a virtual
// cluster. Both identify the same Foghorn entry through the manifest topology.
func diagnosticServiceServesTarget(manifest *inventory.Manifest, svc inventory.ServiceConfig, target string) bool {
	clusters := append([]string{svc.Cluster}, svc.Clusters...)
	for _, id := range clusters {
		if id == target {
			return true
		}
		cluster, ok := manifest.Clusters[id]
		if !ok {
			continue
		}
		cell := cluster.ControlCell
		if cell == "" {
			cell = cluster.Cell
		}
		if cell == "" {
			cell = id
		}
		if cell == target {
			return true
		}
	}
	return false
}
