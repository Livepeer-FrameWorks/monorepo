package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
)

func newAssetRestoreSegmentsCmd() *cobra.Command {
	var from, service, workDir, outputFormat string
	var fromEdge, apply bool
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "restore-segments <dvr-hash|dvr-playback-id|chapter-id>",
		Short: "Add DVR segments the recording's ledger lacks, timed from their media, and rebuild the chapters they belong to",
		Long: `Restore DVR segments whose media exists but whose ledger rows are missing.

The segments come from the recording's node (--from-edge), which copies the
files the ledger lacks to their storage keys, or from a folder of copies
(--from). Each segment's timing is read from its media with ffprobe and must
fill a whole ledger gap, continuous with the rows before and after it. A copy
of a segment whose row is lost (timing but no media) restores that row at its
own timing when its media lasts as long as the row. Every other segment is
refused with the reason.

Without --apply nothing is added: the command prints the segments, their
timing, the gaps and lost rows they fill and what happens to each chapter.
With --apply the segments are stored and recorded, a chapter the ledger can
rebuild is finalized again from its segments, and a chapter whose published
media the ledger cannot supply (reclaimed, or rows gone) has its published
media rebuilt with the restored segments and published through asset restore
--repair. A repeated run finds nothing to add.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromEdge && from != "" {
				return fmt.Errorf("pass at most one of --from-edge and --from <dir>")
			}
			if outputFormat != "text" && outputFormat != "json" {
				return fmt.Errorf("--output is text or json, not %q", outputFormat)
			}
			// With --output json the account of the run goes to stderr and
			// stdout holds only the JSON report.
			w := cmd.OutOrStdout()
			var report *segmentRepairReport
			if outputFormat == "json" {
				w, report = cmd.ErrOrStderr(), &segmentRepairReport{Chapters: []segmentRepairChapterReport{}}
			}
			return withOperatorAssetCellResolver(cmd.Context(), args[0], service, func(ctx context.Context, client *fhclient.GRPCClient, identity *commodorepb.AdminResolveAssetResponse, resolve assetResolver) error {
				dvrHash := identity.GetDvrHash()
				if dvrHash == "" {
					dvrHash = identity.GetArtifactHash()
				}
				opts := segmentRepairOptions{
					TenantID: identity.GetTenantId(), DVRHash: dvrHash, FromEdge: fromEdge, Folder: from, Apply: apply, WorkDir: workDir,
					Report: report,
				}
				opts.Publish = func(ctx context.Context, chapter *foghornpb.DVRSegmentRepairChapter, file string, published []assetRestoreTrack) (string, error) {
					chapterIdentity, err := resolve(ctx, chapter.GetChapterId())
					if err != nil {
						return "", err
					}
					if chapterIdentity.GetArtifactHash() != chapter.GetPlaybackArtifactHash() {
						return "", fmt.Errorf("chapter %s resolves to %s, Foghorn names %s", chapter.GetChapterId(), chapterIdentity.GetArtifactHash(), chapter.GetPlaybackArtifactHash())
					}
					var attempt string
					err = runAssetRestore(ctx, w, client, chapterIdentity, file, assetRestoreOptions{
						Repair: true, Wait: wait, SegmentRepair: true, Published: func(id string) { attempt = id },
						StoredTracks: func(context.Context) ([]assetRestoreTrack, error) { return published, nil },
						Inspect: func(ctx context.Context) (*foghornpb.InspectAssetResponse, error) {
							return client.InspectAsset(ctx, &foghornpb.InspectAssetRequest{TenantId: chapterIdentity.GetTenantId(), ArtifactHash: chapterIdentity.GetArtifactHash()})
						},
					})
					return attempt, err
				}
				opts.PublishedURL = func(ctx context.Context, chapter *foghornpb.DVRSegmentRepairChapter) (string, error) {
					chapterIdentity, err := resolve(ctx, chapter.GetChapterId())
					if err != nil {
						return "", err
					}
					grant, err := issueAssetShare(ctx, assetShareCalls{
						record: func(_ context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
							return recordDiagnosticAccess(cmd.Context(), req)
						},
						share: client.ShareAsset,
					}, chapterIdentity, 6*time.Hour, "", service)
					if err != nil {
						return "", err
					}
					return grant.GetDownloadUrl(), nil
				}
				if err := runSegmentRepair(ctx, w, client, opts); err != nil {
					return err
				}
				if report == nil {
					return nil
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			})
		},
	}
	cmd.Flags().BoolVar(&fromEdge, "from-edge", false, "take the segment files from the recording's node")
	cmd.Flags().StringVar(&from, "from", "", "take the segment files from this folder of copies")
	cmd.Flags().BoolVar(&apply, "apply", false, "add the segments and rebuild their chapters (without it, only print the plan)")
	cmd.Flags().StringVar(&workDir, "work-dir", "", "folder for the rebuilt chapter media (default: the system temporary folder)")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query")
	cmd.Flags().StringVar(&outputFormat, "output", "text", "text, or json: a report of each rebuilt chapter's pieces on stdout, the account of the run on stderr")
	cmd.Flags().DurationVar(&wait, "wait", 30*time.Minute, "how long each rebuilt chapter waits until every node copy and the stored index describe it")
	return cmd
}

// segmentRepairClient is the part of the Foghorn client a segment repair uses.
type segmentRepairClient interface {
	PlanDVRSegmentRepair(ctx context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error)
	CommitDVRSegmentRepair(ctx context.Context, req *foghornpb.CommitDVRSegmentRepairRequest) (*foghornpb.CommitDVRSegmentRepairResponse, error)
	SettleDVRSegmentRepairChapter(ctx context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error)
}

// segmentRepairOptions are the choices of one repair. PublishedURL reads a
// reclaimed chapter's published media; Publish publishes its rebuilt file
// through asset restore --repair.
type segmentRepairOptions struct {
	TenantID, DVRHash string
	FromEdge          bool
	Folder            string
	Apply             bool
	WorkDir           string
	PublishedURL      func(context.Context, *foghornpb.DVRSegmentRepairChapter) (string, error)
	// Publish returns the attempt of the restore that published the file.
	Publish func(ctx context.Context, chapter *foghornpb.DVRSegmentRepairChapter, file string, published []assetRestoreTrack) (string, error)
	// Report, when set, collects each published rebuild's pieces.
	Report *segmentRepairReport
}

// segmentRepairReport is the --output json report of a repair: the chapters
// whose media it rebuilt and published.
type segmentRepairReport struct {
	Chapters []segmentRepairChapterReport `json:"chapters"`
}

// segmentRepairChapterReport is one rebuilt chapter: the published file's
// SHA-256 and its pieces in order. OffsetMs maps the file's timestamps to the
// wall clock (wall = file + OffsetMs).
type segmentRepairChapterReport struct {
	ChapterID string                     `json:"chapter_id"`
	SHA256    string                     `json:"sha256"`
	OffsetMs  int64                      `json:"offset_ms"`
	Pieces    []segmentRepairPieceReport `json:"pieces"`
}

// segmentRepairPieceReport is one piece of a rebuilt chapter: a restored
// segment (Segment set) or a run of the media published before (Run), where
// it starts and ends in the file's timestamps and on the wall clock, and
// where its first picture is in the file. A restored segment starts at its
// earliest decoding time, as the finalize places a segment, so its picture
// follows its start by its B-frame reordering.
type segmentRepairPieceReport struct {
	Segment        string `json:"segment,omitempty"`
	Run            int    `json:"run"`
	FileStartMs    int64  `json:"file_start_ms"`
	FileEndMs      int64  `json:"file_end_ms"`
	PictureStartMs int64  `json:"picture_start_ms"`
	WallStartMs    int64  `json:"wall_start_ms"`
	WallEndMs      int64  `json:"wall_end_ms"`
}

// segmentRepairPollInterval is how often a repair asks whether the node has
// listed and stored the recording's files.
var segmentRepairPollInterval = 3 * time.Second

// probeSegmentMedia reads a segment's main video track's first and last
// packet, in ms of its media timeline.
var probeSegmentMedia = func(ctx context.Context, source string) (first, end int64, err error) {
	_, _, packets, err := probeMainMedia(ctx, source)
	if err != nil {
		return 0, 0, err
	}
	if len(packets) == 0 {
		return 0, 0, fmt.Errorf("%s has no video packets", redactURL(source))
	}
	first, end = packets[0].StartMs, packets[0].EndMs
	for _, p := range packets {
		first, end = min(first, p.StartMs), max(end, p.EndMs)
	}
	return first, end, nil
}

// probePublishedMedia reads a published chapter's tracks and the runs of its
// main video between timestamp jumps.
var probePublishedMedia = func(ctx context.Context, source string) ([]assetRestoreTrack, []mediaSpan, error) {
	tracks, _, packets, err := probeMainMedia(ctx, source)
	if err != nil {
		return nil, nil, err
	}
	return tracks, mediaRuns(packets), nil
}

// spliceChapter builds the rebuilt media of a chapter into dir.
var spliceChapter = buildChapterSplice

// uploadSegment stores a local copy under a presigned PUT.
var uploadSegment = uploadSegmentCopy

func runSegmentRepair(ctx context.Context, w io.Writer, client segmentRepairClient, opts segmentRepairOptions) error {
	var files []*foghornpb.DVRSegmentRepairFile
	local := map[string]string{}
	if !opts.FromEdge && opts.Folder != "" {
		var err error
		if files, local, err = listSegmentRepairFolder(opts.Folder); err != nil {
			return err
		}
	}
	plan, err := planSegmentRepair(ctx, w, client, opts, files)
	if err != nil {
		return err
	}
	if plan.GetEdgeError() != "" {
		_, _ = fmt.Fprintf(w, "Warning: %s\n", plan.GetEdgeError())
	}

	sources := map[string]string{}
	for _, c := range plan.GetCandidates() {
		if c.GetStored() {
			sources[c.GetSegmentName()] = c.GetDownloadUrl()
		} else {
			sources[c.GetSegmentName()] = local[c.GetSegmentName()]
		}
	}
	var anchors []dvrpolicy.Anchor
	for _, a := range plan.GetAnchors() {
		if first, _, probeErr := probeSegmentMedia(ctx, a.GetDownloadUrl()); probeErr == nil {
			anchors = append(anchors, dvrpolicy.Anchor{Name: a.GetSegmentName(), LedgerStartMs: a.GetMediaStartMs(), MediaFirstMs: first})
		}
	}
	media := make([]dvrpolicy.MediaSegment, 0, len(plan.GetCandidates()))
	var refused []dvrpolicy.SegmentRefusal
	var lostPlaced []dvrpolicy.SegmentPlacement
	for _, c := range plan.GetCandidates() {
		first, end, probeErr := probeSegmentMedia(ctx, sources[c.GetSegmentName()])
		if probeErr != nil {
			refused = append(refused, dvrpolicy.SegmentRefusal{Name: c.GetSegmentName(), Reason: probeErr.Error()})
			continue
		}
		m := dvrpolicy.MediaSegment{Name: c.GetSegmentName(), FirstMs: first, EndMs: end}
		if c.GetLostRow() != nil {
			placement, reason := placeOnLostRow(m, c.GetLostRow(), anchors)
			if reason != "" {
				refused = append(refused, dvrpolicy.SegmentRefusal{Name: m.Name, Reason: reason})
			} else {
				lostPlaced = append(lostPlaced, placement)
			}
			continue
		}
		media = append(media, m)
	}
	gaps := make([]dvrpolicy.LedgerGap, 0, len(plan.GetGaps()))
	for _, g := range plan.GetGaps() {
		gaps = append(gaps, dvrpolicy.LedgerGap{StartMs: g.GetStartMs(), EndMs: g.GetEndMs(), Before: g.GetBefore(), After: g.GetAfter()})
	}
	fit := dvrpolicy.FitSegmentsInGaps(gaps, plan.GetInLedger(), media, anchors)
	fit.Refused = append(refused, fit.Refused...)
	fit.InLedger = plan.GetInLedger()
	fit.Placed = append(lostPlaced, fit.Placed...)
	sort.Slice(fit.Placed, func(i, j int) bool { return fit.Placed[i].StartMs < fit.Placed[j].StartMs })

	sizes := map[string]int64{}
	for _, c := range plan.GetCandidates() {
		sizes[c.GetSegmentName()] = c.GetSizeBytes()
	}
	writeSegmentRepairFit(w, plan, fit, len(files))

	splices, settles, records, err := classifySegmentRepairChapters(ctx, w, opts, plan.GetChapters(), fit.Placed, sources)
	if err != nil {
		return err
	}
	writeSegmentRepairChapters(w, plan.GetChapters(), fit.Placed, splices)
	for _, chapter := range records {
		_, _ = fmt.Fprintf(w, "Chapter %s: an operator restore (%s) replaced its media; the ledger segments the restored file holds are recorded as held\n",
			chapter.GetChapterId(), chapter.GetUnrecordedRestoreAttemptId())
	}

	if len(fit.Placed) == 0 && len(splices) == 0 && len(settles) == 0 && len(records) == 0 {
		_, _ = fmt.Fprintln(w, "Nothing to repair: no segment fits a ledger gap or a lost row, and no chapter lacks a restored segment.")
		return nil
	}
	if !opts.Apply {
		for _, ps := range settles {
			if _, err = settleablePending(ctx, w, ps); err != nil {
				return fmt.Errorf("chapter %s: %w", ps.chapter.GetChapterId(), err)
			}
		}
		if opts.FromEdge {
			_, _ = fmt.Fprintln(w, "Dry run: the node copied the files the ledger lacks to their storage keys so they could be read; the ledger and the chapters are unchanged. Pass --apply to repair.")
		} else {
			_, _ = fmt.Fprintln(w, "Dry run: nothing was changed. Pass --apply to repair.")
		}
		return nil
	}

	// untaken names chapters that hold stored segments but were neither
	// queued nor listed for a splice; it is returned after the splices run.
	var untaken error
	if len(fit.Placed) > 0 {
		uploads := map[string]string{}
		for _, c := range plan.GetCandidates() {
			if !c.GetStored() {
				uploads[c.GetSegmentName()] = c.GetUploadUrl()
			}
		}
		placements := make([]*foghornpb.DVRSegmentRepairPlacement, 0, len(fit.Placed))
		for _, p := range fit.Placed {
			if url, upload := uploads[p.Name]; upload {
				if err = uploadSegment(ctx, local[p.Name], url); err != nil {
					return fmt.Errorf("store %s: %w", p.Name, err)
				}
			}
			placements = append(placements, &foghornpb.DVRSegmentRepairPlacement{
				SegmentName: p.Name, MediaStartMs: p.StartMs, MediaEndMs: p.EndMs, DurationMs: p.DurationMs, SizeBytes: sizes[p.Name],
			})
		}
		committed, commitErr := client.CommitDVRSegmentRepair(ctx, &foghornpb.CommitDVRSegmentRepairRequest{
			TenantId: opts.TenantID, DvrHash: opts.DVRHash, FromEdge: opts.FromEdge, EdgeRequestId: plan.GetEdgeRequestId(), Segments: placements,
		})
		if commitErr != nil {
			return commitErr
		}
		_, _ = fmt.Fprintf(w, "Added %d ledger rows and restored the media of %d lost rows (repair %s)\n",
			len(committed.GetInserted()), len(committed.GetRestored()), committed.GetRepairId())
		for _, id := range committed.GetRequeuedChapterIds() {
			_, _ = fmt.Fprintf(w, "Queued chapter %s for finalization from its stored segments\n", id)
		}
		untaken = checkChaptersTakeSegments(plan.GetChapters(), fit.Placed, committed)
	}
	// Rows restored by the commit have copies only in a plan read after it,
	// and only the content of those copies may name them in a settle.
	if len(fit.Placed) > 0 {
		after, planErr := client.PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{TenantId: opts.TenantID, DvrHash: opts.DVRHash})
		if planErr != nil {
			return errors.Join(planErr, untaken)
		}
		if _, settles, records, err = classifySegmentRepairChapters(ctx, io.Discard, opts, after.GetChapters(), nil, nil); err != nil {
			return errors.Join(err, untaken)
		}
	}
	for _, ps := range settles {
		pending, settleErr := settleablePending(ctx, w, ps)
		if settleErr != nil {
			return errors.Join(fmt.Errorf("chapter %s: %w", ps.chapter.GetChapterId(), settleErr), untaken)
		}
		if len(pending.names) == 0 {
			continue
		}
		settled, settleErr := client.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
			TenantId: opts.TenantID, DvrHash: opts.DVRHash, ChapterId: ps.chapter.GetChapterId(), SegmentNames: pending.names,
			RemainingGaps:    int32(ps.rebuild.Splice.HolesAfter), //nolint:gosec // bounded by the chapter's segment count
			RestoreAttemptId: ps.chapter.GetRestoreAttemptId(), CoveredSegmentNames: pending.covered,
		})
		if settleErr != nil {
			return errors.Join(fmt.Errorf("chapter %s: %w", ps.chapter.GetChapterId(), settleErr), untaken)
		}
		_, _ = fmt.Fprintf(w, "Chapter %s holds its restored segments; %d stored copies were reclaimed\n", ps.chapter.GetChapterId(), settled.GetReclaimed())
	}
	for _, chapter := range records {
		if opts.PublishedURL == nil {
			return fmt.Errorf("chapter %s: the published media cannot be read", chapter.GetChapterId())
		}
		published, urlErr := opts.PublishedURL(ctx, chapter)
		if urlErr != nil {
			return fmt.Errorf("chapter %s: %w", chapter.GetChapterId(), urlErr)
		}
		if err = recordChapterCoverage(ctx, w, client, opts.TenantID, opts.DVRHash, chapter, published, chapter.GetUnrecordedRestoreAttemptId()); err != nil {
			return errors.Join(fmt.Errorf("chapter %s: %w", chapter.GetChapterId(), err), untaken)
		}
	}
	if len(splices) == 0 {
		return untaken
	}

	// The rows are recorded now; the stored rows each such chapter lacks come
	// from Foghorn, so an interrupted rebuild resumes on the next run.
	replan, err := client.PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{TenantId: opts.TenantID, DvrHash: opts.DVRHash})
	if err != nil {
		return err
	}
	for _, chapter := range replan.GetChapters() {
		if !chapter.GetRebuiltFromPublished() || len(chapter.GetLacking()) == 0 {
			continue
		}
		if err = rebuildChapter(ctx, w, client, opts, chapter); err != nil {
			return errors.Join(fmt.Errorf("chapter %s: %w", chapter.GetChapterId(), err), untaken)
		}
	}
	return untaken
}

// spliceLacks names the filled segments whose stored copy's pictures are not
// in the rebuilt file at their place. The place is the splice's own: the
// file's first picture is its first piece's start on the wall clock, so no
// search for a place is needed and a picture that repeats elsewhere proves
// nothing.
func spliceLacks(ctx context.Context, file string, splice chapterSplice) ([]string, error) {
	frames, err := probeKeyframes(ctx, file)
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 || len(splice.Pieces) == 0 {
		return nil, fmt.Errorf("the rebuilt media has no key frames")
	}
	offset := splice.Pieces[0].pictureWallMs() - frames[0].PtsMs
	var missing []string
	for _, s := range splice.Filled {
		copyFrames, probeErr := probeKeyframes(ctx, s.Source)
		if probeErr != nil && !errors.Is(probeErr, errNoStoredObject) {
			return nil, fmt.Errorf("stored segment %s: %w", s.Name, probeErr)
		}
		row := ledgerKeyframes(&foghornpb.DVRSegmentRepairRow{SegmentName: s.Name, MediaStartMs: s.StartMs + s.PictureLeadMs}, copyFrames)
		if !contentAt(frames, row, offset) {
			missing = append(missing, s.Name)
		}
	}
	return missing, nil
}

// pendingSettle is a chapter whose published media already holds repaired
// rows by its timestamps, published by a restore no repair settled: a repair
// whose wait ended before it settled them. names are those rows: candidates
// only, settled when heldByContent finds their content in that media.
type pendingSettle struct {
	chapter *foghornpb.DVRSegmentRepairChapter
	rebuild chapterRebuild
	names   []string
}

// settledRows are the rows one settle names: names its repaired rows, covered
// the other rows the published media holds.
type settledRows struct {
	names   []string
	covered []string
}

// splitHeld splits the rows heldByContent found in a file into the
// candidates, the rows the settle restores, and the other rows it holds.
func splitHeld(held, candidates []string) settledRows {
	var out settledRows
	for _, name := range held {
		if slices.Contains(candidates, name) {
			out.names = append(out.names, name)
		} else {
			out.covered = append(out.covered, name)
		}
	}
	return out
}

// settleablePending compares a pending settle's published media with the
// chapter's stored copies (heldByContent) and returns the rows it settles.
func settleablePending(ctx context.Context, w io.Writer, ps pendingSettle) (settledRows, error) {
	placement, _, err := heldByContent(ctx, w, ps.chapter, ps.rebuild.Published, nil)
	if err != nil {
		return settledRows{}, err
	}
	rows := splitHeld(placement.covered, ps.names)
	if len(rows.names) == 0 {
		_, _ = fmt.Fprintf(w, "Chapter %s: its published media, from restore %s, holds none of the repaired segments %s by content; nothing is settled\n",
			ps.chapter.GetChapterId(), ps.chapter.GetRestoreAttemptId(), strings.Join(ps.names, ", "))
		return rows, nil
	}
	_, _ = fmt.Fprintf(w, "Chapter %s: its published media, from restore %s, holds the repaired segments %s; their stored copies are reclaimed\n",
		ps.chapter.GetChapterId(), ps.chapter.GetRestoreAttemptId(), strings.Join(rows.names, ", "))
	return rows, nil
}

// classifySegmentRepairChapters sorts the chapters whose published media the
// ledger cannot supply by what a repair does with them: splices rebuild it
// with the segments it lacks, those an earlier repair stored and those placed
// now; settles are pending settles; records are chapters whose media an
// operator restore replaced with no recorded provenance and nothing to
// splice, whose held rows are recorded so reclaim may take their copies
// again.
func classifySegmentRepairChapters(ctx context.Context, w io.Writer, opts segmentRepairOptions, chapters []*foghornpb.DVRSegmentRepairChapter,
	placed []dvrpolicy.SegmentPlacement, sources map[string]string,
) (map[string]chapterRebuild, []pendingSettle, []*foghornpb.DVRSegmentRepairChapter, error) {
	splices := map[string]chapterRebuild{}
	var settles []pendingSettle
	var records []*foghornpb.DVRSegmentRepairChapter
	for _, chapter := range chapters {
		if !chapter.GetRebuiltFromPublished() {
			continue
		}
		lacking := chapterLacking(chapter, placed, sources)
		if len(lacking) == 0 {
			if chapter.GetUnrecordedRestoreAttemptId() != "" {
				records = append(records, chapter)
			}
			continue
		}
		rebuild, err := planChapterRebuild(ctx, opts, chapter, lacking)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("chapter %s: %w", chapter.GetChapterId(), err)
		}
		if len(rebuild.Splice.Filled) == 0 {
			if names := repairedCovered(chapter, rebuild.Splice.Covered); len(names) > 0 {
				settles = append(settles, pendingSettle{chapter: chapter, rebuild: rebuild, names: names})
				continue
			}
			if chapter.GetUnrecordedRestoreAttemptId() != "" {
				records = append(records, chapter)
				continue
			}
			_, _ = fmt.Fprintf(w, "Chapter %s: its published media already holds %s\n", chapter.GetChapterId(), strings.Join(rebuild.Splice.Covered, ", "))
			continue
		}
		splices[chapter.GetChapterId()] = rebuild
	}
	return splices, settles, records, nil
}

// repairedCovered returns the repaired lacking rows of chapter whose time its
// published media covers, when an unsettled restore published that media:
// the candidates of a pending settle.
func repairedCovered(chapter *foghornpb.DVRSegmentRepairChapter, covered []string) []string {
	if chapter.GetRestoreAttemptId() == "" {
		return nil
	}
	repaired := map[string]bool{}
	for _, l := range chapter.GetLacking() {
		if l.GetRepaired() {
			repaired[l.GetSegmentName()] = true
		}
	}
	var out []string
	for _, name := range covered {
		if repaired[name] {
			out = append(out, name)
		}
	}
	return out
}

// startsInChapter reports whether a placed segment belongs to chapter: like
// Foghorn's ledger, a segment belongs to the chapter its media starts in.
func startsInChapter(p dvrpolicy.SegmentPlacement, chapter *foghornpb.DVRSegmentRepairChapter) bool {
	return p.StartMs >= chapter.GetStartMs() && p.StartMs < chapter.GetEndMs()
}

// checkChaptersTakeSegments returns an error naming each published chapter
// that holds placed segments in its range while the commit neither queued it
// for finalization nor listed it for a splice: its media would stay without
// them.
func checkChaptersTakeSegments(chapters []*foghornpb.DVRSegmentRepairChapter, placed []dvrpolicy.SegmentPlacement, committed *foghornpb.CommitDVRSegmentRepairResponse) error {
	taken := map[string]bool{}
	for _, id := range committed.GetRequeuedChapterIds() {
		taken[id] = true
	}
	for _, id := range committed.GetSpliceChapterIds() {
		taken[id] = true
	}
	var left []string
	for _, chapter := range chapters {
		switch chapter.GetState() {
		case "finalized", "frozen", "reclaimed":
		default:
			continue
		}
		if taken[chapter.GetChapterId()] {
			continue
		}
		for _, p := range placed {
			if startsInChapter(p, chapter) {
				left = append(left, chapter.GetChapterId())
				break
			}
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("segments stored, but chapters %s were neither queued for finalization nor listed for a splice; run the repair again to rebuild them", strings.Join(left, ", "))
	}
	return nil
}

// placeOnLostRow places a copy on the lost_local row of its name, at the
// row's timing, when the copy's media lasts as long as the row within
// dvrpolicy.SegmentFitToleranceMs and, when stored rows anchor the
// recording's media timeline, its media starts at the row's start under one
// of those anchors within that tolerance: segments of one length are alike in
// name and duration, so only their place on the timeline tells them apart.
// Otherwise it returns why not.
func placeOnLostRow(m dvrpolicy.MediaSegment, row *foghornpb.DVRSegmentRepairLostRow, anchors []dvrpolicy.Anchor) (dvrpolicy.SegmentPlacement, string) {
	if d := (m.EndMs - m.FirstMs) - row.GetDurationMs(); d > dvrpolicy.SegmentFitToleranceMs || -d > dvrpolicy.SegmentFitToleranceMs {
		return dvrpolicy.SegmentPlacement{}, fmt.Sprintf("its media lasts %s s, its lost ledger row (%s - %s) %s s",
			seconds(m.EndMs-m.FirstMs), dvrpolicy.WallTime(row.GetMediaStartMs()), dvrpolicy.WallTime(row.GetMediaEndMs()), seconds(row.GetDurationMs()))
	}
	if len(anchors) > 0 {
		onRow := false
		for _, a := range anchors {
			d := m.FirstMs + a.LedgerStartMs - a.MediaFirstMs - row.GetMediaStartMs()
			onRow = onRow || (d <= dvrpolicy.SegmentFitToleranceMs && -d <= dvrpolicy.SegmentFitToleranceMs)
		}
		if !onRow {
			a := anchors[0]
			start := m.FirstMs + a.LedgerStartMs - a.MediaFirstMs
			return dvrpolicy.SegmentPlacement{}, fmt.Sprintf("its media lands at %s under the timeline stored segment %s anchors, its lost ledger row starts at %s",
				dvrpolicy.WallTime(start), a.Name, dvrpolicy.WallTime(row.GetMediaStartMs()))
		}
	}
	return dvrpolicy.SegmentPlacement{
		Name: m.Name, StartMs: row.GetMediaStartMs(), EndMs: row.GetMediaEndMs(), DurationMs: row.GetDurationMs(),
		OnLostRow: true,
	}, ""
}

// planSegmentRepair asks Foghorn for the plan, waiting while the recording's
// node lists and stores its files.
func planSegmentRepair(ctx context.Context, w io.Writer, client segmentRepairClient, opts segmentRepairOptions, files []*foghornpb.DVRSegmentRepairFile) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	req := &foghornpb.PlanDVRSegmentRepairRequest{TenantId: opts.TenantID, DvrHash: opts.DVRHash, FromEdge: opts.FromEdge, Files: files}
	announced := false
	for {
		plan, err := client.PlanDVRSegmentRepair(ctx, req)
		if err != nil {
			return nil, err
		}
		if !plan.GetEdgePending() {
			return plan, nil
		}
		if !announced {
			_, _ = fmt.Fprintf(w, "Waiting for node %s to list the recording's files and store those the ledger lacks...\n", plan.GetEdgeNodeId())
			announced = true
		}
		req.EdgeRequestId = plan.GetEdgeRequestId()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(segmentRepairPollInterval):
		}
	}
}

// listSegmentRepairFolder lists the segment files of a folder of copies: the
// regular, nonempty files with a segment name, not descending into folders.
func listSegmentRepairFolder(dir string) ([]*foghornpb.DVRSegmentRepairFile, map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var files []*foghornpb.DVRSegmentRepairFile
	paths := map[string]string{}
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() || info.Size() == 0 || !dvrpolicy.ValidSegmentName(entry.Name()) ||
			!strings.HasSuffix(entry.Name(), ".ts") {
			continue
		}
		files = append(files, &foghornpb.DVRSegmentRepairFile{SegmentName: entry.Name(), SizeBytes: info.Size()})
		paths[entry.Name()] = filepath.Join(dir, entry.Name())
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("%s holds no segment files", dir)
	}
	return files, paths, nil
}

// uploadSegmentCopy stores a local copy under the presigned PUT of its key.
func uploadSegmentCopy(ctx context.Context, path, url string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, file)
	if err != nil {
		return fmt.Errorf("invalid upload URL from Foghorn")
	}
	request.ContentLength = info.Size()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("upload failed: %w", redactedError{err})
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("storage returned HTTP %d", response.StatusCode)
	}
	return nil
}

// chapterLacking is what a chapter's media lacks: the stored rows an earlier
// repair added and the placements of this run inside its range.
func chapterLacking(chapter *foghornpb.DVRSegmentRepairChapter, placed []dvrpolicy.SegmentPlacement, sources map[string]string) []lackingSegment {
	seen := map[string]bool{}
	var lacking []lackingSegment
	for _, row := range chapter.GetLacking() {
		seen[row.GetSegmentName()] = true
		lacking = append(lacking, lackingSegment{Name: row.GetSegmentName(), StartMs: row.GetMediaStartMs(), EndMs: row.GetMediaEndMs(), Source: row.GetDownloadUrl()})
	}
	for _, p := range placed {
		if !seen[p.Name] && p.StartMs < chapter.GetEndMs() && p.EndMs > chapter.GetStartMs() {
			lacking = append(lacking, lackingSegment{Name: p.Name, StartMs: p.StartMs, EndMs: p.EndMs, Source: sources[p.Name]})
		}
	}
	sort.Slice(lacking, func(i, j int) bool { return lacking[i].StartMs < lacking[j].StartMs })
	return lacking
}

// chapterRebuild is a reclaimed chapter's planned splice and the published
// media it starts from.
type chapterRebuild struct {
	Splice    chapterSplice
	Runs      []mediaSpan
	Published string
	Tracks    []assetRestoreTrack
}

func planChapterRebuild(ctx context.Context, opts segmentRepairOptions, chapter *foghornpb.DVRSegmentRepairChapter, lacking []lackingSegment) (chapterRebuild, error) {
	if opts.PublishedURL == nil {
		return chapterRebuild{}, fmt.Errorf("the published media cannot be read")
	}
	published, err := opts.PublishedURL(ctx, chapter)
	if err != nil {
		return chapterRebuild{}, err
	}
	tracks, runs, err := probePublishedMedia(ctx, published)
	if err != nil {
		return chapterRebuild{}, err
	}
	if err = probePictureLeads(ctx, lacking); err != nil {
		return chapterRebuild{}, err
	}
	splice, err := planChapterSplice(runs, lacking, chapter.GetActualMediaStartMs())
	if err != nil {
		return chapterRebuild{}, err
	}
	return chapterRebuild{Splice: splice, Runs: runs, Published: published, Tracks: tracks}, nil
}

// rebuildChapter splices a reclaimed chapter's published media with the
// stored rows it lacks, publishes the result through asset restore --repair
// and then settles the rows: their media is in the chapter, so their storage
// copies go the way of a reclaim.
func rebuildChapter(ctx context.Context, w io.Writer, client segmentRepairClient, opts segmentRepairOptions, chapter *foghornpb.DVRSegmentRepairChapter) error {
	rebuild, err := planChapterRebuild(ctx, opts, chapter, chapterLacking(chapter, nil, nil))
	if err != nil {
		return err
	}
	// Rows whose media the published file already holds keep their stored
	// copies: settling needs a publish after they were stored.
	if len(rebuild.Splice.Filled) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp(opts.WorkDir, "chapter-splice-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	_, _ = fmt.Fprintf(w, "Rebuilding chapter %s: %d segments into %d holes\n", chapter.GetChapterId(), len(rebuild.Splice.Filled), rebuild.Splice.HolesBefore-rebuild.Splice.HolesAfter)
	file, err := spliceChapter(ctx, dir, rebuild.Published, rebuild.Runs, rebuild.Splice)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(rebuild.Splice.Filled))
	for _, s := range rebuild.Splice.Filled {
		names = append(names, s.Name)
	}
	if missing, checkErr := spliceLacks(ctx, file, rebuild.Splice); checkErr != nil {
		return checkErr
	} else if len(missing) > 0 {
		return fmt.Errorf("the rebuilt media does not hold %s at their place; it was not published", strings.Join(missing, ", "))
	}
	// The rebuilt file is what the publish stores, so the rows it holds are
	// found in it before the publish replaces the published object.
	placement, _, err := heldByContent(ctx, w, chapter, file, rebuild.Splice.placedLeads())
	if err != nil {
		return err
	}
	rows := splitHeld(placement.covered, names)
	var entry segmentRepairChapterReport
	if opts.Report != nil {
		if entry, err = chapterRebuildReport(ctx, chapter.GetChapterId(), file, rebuild.Splice); err != nil {
			return err
		}
	}
	attempt, err := opts.Publish(ctx, chapter, file, rebuild.Tracks)
	if err != nil {
		return err
	}
	if opts.Report != nil {
		opts.Report.Chapters = append(opts.Report.Chapters, entry)
	}
	if len(rows.names) == 0 {
		_, _ = fmt.Fprintf(w, "Chapter %s: the rebuilt media holds none of the segments %s by content; nothing is settled and their stored copies are kept\n",
			chapter.GetChapterId(), strings.Join(names, ", "))
		return nil
	}
	settled, err := client.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
		TenantId: opts.TenantID, DvrHash: opts.DVRHash, ChapterId: chapter.GetChapterId(), SegmentNames: rows.names,
		RemainingGaps:    int32(rebuild.Splice.HolesAfter), //nolint:gosec // bounded by the chapter's segment count
		RestoreAttemptId: attempt, CoveredSegmentNames: rows.covered,
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "Chapter %s holds its restored segments; %d stored copies were reclaimed\n", chapter.GetChapterId(), settled.GetReclaimed())
	return nil
}

// fileSHA256 is the hex SHA-256 of a local file.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // the rebuilt file this run wrote
	if err != nil {
		return "", err
	}
	defer f.Close()
	digest := sha256.New()
	if _, err = io.Copy(digest, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// chapterRebuildReport describes a rebuilt file for --output json. The join
// puts the first piece's picture at the file's video start and every other
// piece at its wall-clock distance from it.
func chapterRebuildReport(ctx context.Context, chapterID, file string, splice chapterSplice) (segmentRepairChapterReport, error) {
	times, err := probePieceTimes(ctx, file)
	if err != nil {
		return segmentRepairChapterReport{}, err
	}
	sum, err := fileSHA256(file)
	if err != nil {
		return segmentRepairChapterReport{}, err
	}
	origin := splice.Pieces[0].pictureWallMs()
	videoStart := int64(math.Round(times.videoStartMs))
	entry := segmentRepairChapterReport{ChapterID: chapterID, SHA256: sum, OffsetMs: origin - videoStart}
	for _, p := range splice.Pieces {
		entry.Pieces = append(entry.Pieces, segmentRepairPieceReport{Segment: p.Segment, Run: p.Run,
			FileStartMs: p.WallStartMs - entry.OffsetMs, FileEndMs: p.WallEndMs - entry.OffsetMs,
			PictureStartMs: p.pictureWallMs() - entry.OffsetMs, WallStartMs: p.WallStartMs, WallEndMs: p.WallEndMs})
	}
	return entry, nil
}

func writeSegmentRepairFit(w io.Writer, plan *foghornpb.PlanDVRSegmentRepairResponse, fit dvrpolicy.FitResult, folderFiles int) {
	var gapMs int64
	for _, g := range plan.GetGaps() {
		gapMs += g.GetEndMs() - g.GetStartMs()
	}
	_, _ = fmt.Fprintf(w, "Ledger: %d rows, %d gaps totalling %s s, %d rows without media (lost) totalling %s s\n",
		plan.GetLedgerRows(), len(plan.GetGaps()), seconds(gapMs), plan.GetLostRows(), seconds(plan.GetLostMs()))
	if plan.GetEdgeNodeId() != "" {
		_, _ = fmt.Fprintf(w, "Source: node %s, %d files the ledger lacks, %d it holds\n", plan.GetEdgeNodeId(), len(plan.GetCandidates()), len(fit.InLedger))
	} else {
		_, _ = fmt.Fprintf(w, "Source: %d copies, %d the ledger lacks, %d it holds\n", folderFiles, len(plan.GetCandidates()), len(fit.InLedger))
	}
	if len(fit.Placed) > 0 {
		_, _ = fmt.Fprintf(w, "Segments to add (%d):\n", len(fit.Placed))
		for _, p := range fit.Placed {
			where := "in the gap after " + p.Gap.Before
			if p.OnLostRow {
				where = "on its lost row"
			}
			_, _ = fmt.Fprintf(w, "  %s  %s - %s  %s s  %s\n", p.Name, dvrpolicy.WallTime(p.StartMs), dvrpolicy.WallTime(p.EndMs), seconds(p.DurationMs), where)
		}
	}
	if len(fit.FilledGaps) > 0 {
		_, _ = fmt.Fprintf(w, "Gaps filled (%d):\n", len(fit.FilledGaps))
		for _, g := range fit.FilledGaps {
			_, _ = fmt.Fprintf(w, "  %s - %s  %s s between %s and %s, %d segments\n", dvrpolicy.WallTime(g.StartMs), dvrpolicy.WallTime(g.EndMs), seconds(g.EndMs-g.StartMs), g.Before, g.After, g.Segments)
		}
	}
	if len(fit.Refused) > 0 {
		_, _ = fmt.Fprintf(w, "Refused (%d):\n", len(fit.Refused))
		for _, r := range fit.Refused {
			_, _ = fmt.Fprintf(w, "  %s: %s\n", r.Name, r.Reason)
		}
	}
}

func writeSegmentRepairChapters(w io.Writer, chapters []*foghornpb.DVRSegmentRepairChapter, placed []dvrpolicy.SegmentPlacement, splices map[string]chapterRebuild) {
	for _, chapter := range chapters {
		var inRange int
		for _, p := range placed {
			if startsInChapter(p, chapter) {
				inRange++
			}
		}
		rebuild, rebuilt := splices[chapter.GetChapterId()]
		if inRange == 0 && !rebuilt {
			continue
		}
		label := fmt.Sprintf("Chapter %s (%s, %s, %s - %s)", chapter.GetChapterId(), chapter.GetPlaybackId(), chapter.GetState(),
			dvrpolicy.WallTime(chapter.GetStartMs()), dvrpolicy.WallTime(chapter.GetEndMs()))
		if !rebuilt {
			if chapter.GetRebuiltFromPublished() {
				continue
			}
			_, _ = fmt.Fprintf(w, "%s: finalized again from its stored segments, %d of them restored\n", label, inRange)
			continue
		}
		s := rebuild.Splice
		_, _ = fmt.Fprintf(w, "%s: published media rebuilt with %d segments\n", label, len(s.Filled))
		if chapter.GetLedgerShortfall() != "" {
			_, _ = fmt.Fprintf(w, "  not finalized again from the ledger: %s\n", chapter.GetLedgerShortfall())
		}
		_, _ = fmt.Fprintf(w, "  duration %s s, media %s s -> %s s, holes %d -> %d\n", seconds(chapter.GetDurationMs()), seconds(s.MediaBeforeMs), seconds(s.MediaAfterMs), s.HolesBefore, s.HolesAfter)
		for _, f := range s.Filled {
			_, _ = fmt.Fprintf(w, "  fills %s - %s with %s\n", dvrpolicy.WallTime(f.StartMs), dvrpolicy.WallTime(f.EndMs), f.Name)
		}
		if len(s.Covered) > 0 {
			_, _ = fmt.Fprintf(w, "  already in the published media: %s\n", strings.Join(s.Covered, ", "))
		}
	}
}
