package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Operator segment-ledger repair. A recording's ledger can lack segments
// whose media still exists, on the node that wrote them or in an operator's
// copies. The operator CLI derives each segment's timing from its media and
// checks that it fills a ledger gap (dvrpolicy.FitSegments); these functions
// give it the ledger's gaps and URLs to read and store the media, insert the
// rows once storage holds the media, and settle a reclaimed chapter whose
// media the CLI rebuilt with them.

const (
	// segmentRepairURLTTL bounds the presigned URLs of a plan: the CLI reads
	// or uploads every file of a recording with them.
	segmentRepairURLTTL = 6 * time.Hour
	// segmentRepairEdgeTimeout is how long a node may take to list and upload
	// its files before a plan reports the request as failed.
	segmentRepairEdgeTimeout = 30 * time.Minute
	segmentRepairMaxGaps     = 10000
	segmentRepairMaxFiles    = 20000
	segmentRepairMaxAnchors  = 8
	segmentRepairHeadTimeout = 10 * time.Second
	// segmentRepairRangeMarginMs widens the ledger read around the segments a
	// commit adds, so the rows bounding each gap are read.
	segmentRepairRangeMarginMs = 10 * 60 * 1000
)

// segmentRepairEdgeFile is one file of a node's listing, kept with the edge
// request: in_ledger, stored, uploading or failed.
type segmentRepairEdgeFile struct {
	Name  string                `json:"name"`
	Size  int64                 `json:"size"`
	State string                `json:"state"`
	Error string                `json:"error,omitempty"`
	Lost  *segmentRepairLostRow `json:"lost,omitempty"`
}

// segmentRepairLostRow is the timing of the lost_local row a file's media
// would restore.
type segmentRepairLostRow struct {
	MediaStartMs int64 `json:"media_start_ms"`
	MediaEndMs   int64 `json:"media_end_ms"`
	DurationMs   int64 `json:"duration_ms"`
}

type segmentRepairRecording struct {
	tenantID, hash, prefix, node string
}

func loadSegmentRepairRecording(ctx context.Context, tenantID, hash string) (segmentRepairRecording, error) {
	if db == nil {
		return segmentRepairRecording{}, status.Error(codes.Unavailable, "database unavailable")
	}
	if _, err := uuid.Parse(tenantID); err != nil || hash == "" || len(hash) > 32 || !dvrpolicy.ValidSegmentName(hash) {
		return segmentRepairRecording{}, status.Error(codes.InvalidArgument, "invalid tenant or recording")
	}
	q := foghorndb.New(db)
	// A repair brings media back, so it refuses an account being erased,
	// closed or suspended, as an undelete does.
	inactive, err := q.IsTenantInactiveInCell(ctx, tenantID)
	if err != nil {
		return segmentRepairRecording{}, status.Errorf(codes.Unavailable, "read the account's state: %v", err)
	}
	if inactive {
		return segmentRepairRecording{}, status.Error(codes.FailedPrecondition, "the account is closed, suspended or being erased; its media is not repaired")
	}
	row, err := q.GetDVRSegmentRepairRecording(ctx, foghorndb.GetDVRSegmentRepairRecordingParams{ArtifactHash: hash, TenantID: tenantID})
	if errors.Is(err, sql.ErrNoRows) {
		return segmentRepairRecording{}, status.Error(codes.NotFound, "recording was not found on this cell")
	}
	if err != nil {
		return segmentRepairRecording{}, status.Errorf(codes.Unavailable, "read recording: %v", err)
	}
	if s3Client == nil {
		return segmentRepairRecording{}, status.Error(codes.Unavailable, "media storage unavailable")
	}
	if row.StreamInternalName == "" {
		return segmentRepairRecording{}, status.Error(codes.FailedPrecondition, "recording names no stream, so its storage key is unknown")
	}
	rec := segmentRepairRecording{tenantID: tenantID, hash: hash, node: row.RecordingNode,
		prefix: s3Client.BuildDVRS3Key(tenantID, row.StreamInternalName, hash)}
	if rec.node == "" {
		if holders, holderErr := q.ListDVRRecordingHolderNodes(ctx, hash); holderErr == nil && len(holders) > 0 {
			rec.node = holders[0]
		}
	}
	return rec, nil
}

func (r segmentRepairRecording) key(name string) string { return r.prefix + "/segments/" + name }

// storedObject is whether storage holds a key, its size, and the error of
// the lookup.
type storedObject struct {
	exists bool
	size   int64
	err    error
}

// storedSizes looks up every key in storage, dvrUploadHeadWorkers at a time,
// and returns the result of each key at its index.
func storedSizes(ctx context.Context, keys []string) []storedObject {
	out := make([]storedObject, len(keys))
	var group errgroup.Group
	group.SetLimit(dvrUploadHeadWorkers)
	for i, key := range keys {
		group.Go(func() error {
			headCtx, cancel := context.WithTimeout(ctx, segmentRepairHeadTimeout)
			defer cancel()
			exists, size, _, err := s3Client.HeadObjectInfo(headCtx, key)
			out[i] = storedObject{exists: exists, size: size, err: err}
			return nil
		})
	}
	_ = group.Wait() //nolint:errcheck // every lookup records its own error
	return out
}

// PlanDVRSegmentRepair answers foghornpb.DVRControlService.PlanDVRSegmentRepair.
func PlanDVRSegmentRepair(ctx context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	rec, err := loadSegmentRepairRecording(ctx, req.GetTenantId(), req.GetDvrHash())
	if err != nil {
		return nil, err
	}
	q := foghorndb.New(db)
	resp := &foghornpb.PlanDVRSegmentRepairResponse{}
	var files []*foghornpb.DVRSegmentRepairFile
	var edgeFiles []segmentRepairEdgeFile
	if req.GetFromEdge() {
		if len(req.GetFiles()) > 0 {
			return nil, status.Error(codes.InvalidArgument, "files come from the recording's node with from_edge")
		}
		pending, listed, edgeErr := planEdgeFiles(ctx, rec, req.GetEdgeRequestId(), resp)
		if edgeErr != nil {
			return nil, edgeErr
		}
		if pending {
			return resp, nil
		}
		edgeFiles = listed
	} else {
		files = req.GetFiles()
	}
	if len(files) > segmentRepairMaxFiles || len(edgeFiles) > segmentRepairMaxFiles {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d files per repair", segmentRepairMaxFiles)
	}

	var failures []string
	if req.GetFromEdge() {
		for _, f := range edgeFiles {
			switch f.State {
			case "in_ledger":
				resp.InLedger = append(resp.InLedger, f.Name)
			case "stored":
				url, urlErr := s3Client.GeneratePresignedGET(rec.key(f.Name), segmentRepairURLTTL)
				if urlErr != nil {
					return nil, status.Errorf(codes.Unavailable, "presign %s: %v", f.Name, urlErr)
				}
				c := &foghornpb.DVRSegmentRepairCandidate{SegmentName: f.Name, SizeBytes: f.Size, Stored: true, DownloadUrl: url}
				if f.Lost != nil {
					c.LostRow = &foghornpb.DVRSegmentRepairLostRow{MediaStartMs: f.Lost.MediaStartMs, MediaEndMs: f.Lost.MediaEndMs, DurationMs: f.Lost.DurationMs}
				}
				resp.Candidates = append(resp.Candidates, c)
			default:
				failures = append(failures, fmt.Sprintf("%s: %s", f.Name, f.Error))
			}
		}
	} else {
		names := make([]string, 0, len(files))
		seen := map[string]bool{}
		for _, f := range files {
			if !dvrpolicy.ValidSegmentName(f.GetSegmentName()) || f.GetSizeBytes() <= 0 || seen[f.GetSegmentName()] {
				return nil, status.Errorf(codes.InvalidArgument, "invalid or repeated segment file %.200q", f.GetSegmentName())
			}
			seen[f.GetSegmentName()] = true
			names = append(names, f.GetSegmentName())
		}
		existing, lookupErr := segmentRepairRows(ctx, q, rec, names)
		if lookupErr != nil {
			return nil, status.Errorf(codes.Unavailable, "read ledger: %v", lookupErr)
		}
		var lookup []*foghornpb.DVRSegmentRepairFile
		var keys []string
		for _, f := range files {
			name := f.GetSegmentName()
			if row, ok := existing[name]; ok && row.Status != "lost_local" {
				resp.InLedger = append(resp.InLedger, name)
				continue
			}
			lookup, keys = append(lookup, f), append(keys, rec.key(name))
		}
		objects := storedSizes(ctx, keys)
		for i, f := range lookup {
			name := f.GetSegmentName()
			c := &foghornpb.DVRSegmentRepairCandidate{SegmentName: name, SizeBytes: f.GetSizeBytes()}
			if row, ok := existing[name]; ok {
				c.LostRow = &foghornpb.DVRSegmentRepairLostRow{MediaStartMs: row.MediaStartMs, MediaEndMs: row.MediaEndMs, DurationMs: row.DurationMs}
			}
			if objects[i].err != nil {
				return nil, status.Errorf(codes.Unavailable, "read storage for %s: %v", name, objects[i].err)
			}
			if objects[i].exists && objects[i].size == f.GetSizeBytes() {
				c.Stored = true
				if c.DownloadUrl, err = s3Client.GeneratePresignedGET(rec.key(name), segmentRepairURLTTL); err != nil {
					return nil, status.Errorf(codes.Unavailable, "presign %s: %v", name, err)
				}
			} else if c.UploadUrl, err = s3Client.GeneratePresignedPUT(rec.key(name), segmentRepairURLTTL); err != nil {
				return nil, status.Errorf(codes.Unavailable, "presign %s: %v", name, err)
			}
			resp.Candidates = append(resp.Candidates, c)
		}
	}
	if len(failures) > 0 {
		resp.EdgeError = "the node did not store: " + strings.Join(failures, "; ")
	}

	gaps, err := q.ListDVRLedgerGaps(ctx, foghorndb.ListDVRLedgerGapsParams{ArtifactHash: rec.hash, MinGapMs: dvrpolicy.SegmentFitToleranceMs, RowLimit: segmentRepairMaxGaps})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read ledger gaps: %v", err)
	}
	var gapStarts, gapEnds []int64
	for _, g := range gaps {
		resp.Gaps = append(resp.Gaps, &foghornpb.DVRLedgerGap{StartMs: g.StartMs, EndMs: g.EndMs, Before: g.BeforeName, After: g.AfterName})
		gapStarts, gapEnds = append(gapStarts, g.StartMs), append(gapEnds, g.EndMs)
	}
	// A candidate without a row is placed by its wall-clock time, which the
	// CLI derives from the anchors: they are read for it even when the ledger
	// has no gap, so a refused placement names the overlap.
	rowless := slices.ContainsFunc(resp.Candidates, func(c *foghornpb.DVRSegmentRepairCandidate) bool { return c.GetLostRow() == nil })
	if len(gaps) > 0 || rowless {
		anchors, anchorErr := q.ListDVRSegmentRepairAnchors(ctx, foghorndb.ListDVRSegmentRepairAnchorsParams{
			ArtifactHash: rec.hash, GapStarts: gapStarts, GapEnds: gapEnds, RowLimit: segmentRepairMaxAnchors,
		})
		if anchorErr != nil {
			return nil, status.Errorf(codes.Unavailable, "read anchors: %v", anchorErr)
		}
		for _, a := range anchors {
			url, urlErr := s3Client.GeneratePresignedGET(a.S3Key, segmentRepairURLTTL)
			if urlErr != nil {
				return nil, status.Errorf(codes.Unavailable, "presign anchor: %v", urlErr)
			}
			resp.Anchors = append(resp.Anchors, &foghornpb.DVRSegmentRepairAnchor{SegmentName: a.SegmentName, MediaStartMs: a.MediaStartMs, DownloadUrl: url})
		}
	}
	if resp.Chapters, err = segmentRepairChapters(ctx, q, rec); err != nil {
		return nil, err
	}
	if resp.LedgerRows, err = q.CountDVRLedgerRows(ctx, rec.hash); err != nil {
		return nil, status.Errorf(codes.Unavailable, "count ledger rows: %v", err)
	}
	lost, err := q.CountLostDVRSegments(ctx, foghorndb.CountLostDVRSegmentsParams{TenantID: rec.tenantID, ArtifactHash: rec.hash})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "count lost rows: %v", err)
	}
	resp.LostRows, resp.LostMs = lost.Rows, lost.DurationMs
	return resp, nil
}

// segmentRepairRows returns the ledger rows of names in the recording.
func segmentRepairRows(ctx context.Context, q *foghorndb.Queries, rec segmentRepairRecording, names []string) (map[string]foghorndb.ListArrivedDVRSegmentRowsRow, error) {
	out := make(map[string]foghorndb.ListArrivedDVRSegmentRowsRow, len(names))
	for start := 0; start < len(names); start += dvrSegmentLookupChunk {
		rows, err := q.ListArrivedDVRSegmentRows(context.WithoutCancel(ctx), foghorndb.ListArrivedDVRSegmentRowsParams{
			TenantID: rec.tenantID, ArtifactHash: rec.hash, SegmentNames: names[start:min(start+dvrSegmentLookupChunk, len(names))],
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.SegmentName] = row
		}
	}
	return out, nil
}

// planEdgeFiles starts or reads the edge request of a from_edge plan. It
// returns pending while the node has not reported, and the node's listing
// once it has.
func planEdgeFiles(ctx context.Context, rec segmentRepairRecording, requestID string, resp *foghornpb.PlanDVRSegmentRepairResponse) (bool, []segmentRepairEdgeFile, error) {
	q := foghorndb.New(db)
	if requestID == "" {
		if rec.node == "" {
			return false, nil, status.Error(codes.FailedPrecondition, "no node is known to hold the recording's files")
		}
		requestID = uuid.NewString()
		if err := q.CreateDVRSegmentRepairEdgeRequest(ctx, foghorndb.CreateDVRSegmentRepairEdgeRequestParams{
			RequestID: requestID, TenantID: rec.tenantID, ArtifactHash: rec.hash, NodeID: rec.node,
		}); err != nil {
			return false, nil, status.Errorf(codes.Unavailable, "record edge request: %v", err)
		}
		if _, err := q.DeleteExpiredDVRSegmentRepairEdgeRequests(ctx); err != nil {
			return false, nil, status.Errorf(codes.Unavailable, "expire edge requests: %v", err)
		}
		if err := SendDVRRepairList(rec.node, &ipcpb.DVRRepairListRequest{RequestId: requestID, DvrHash: rec.hash}); err != nil {
			return false, nil, status.Errorf(codes.Unavailable, "node %s is not connected: %v", rec.node, err)
		}
		resp.EdgePending, resp.EdgeRequestId, resp.EdgeNodeId = true, requestID, rec.node
		return true, nil, nil
	}
	row, err := q.GetDVRSegmentRepairEdgeRequest(ctx, requestID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (row.TenantID != rec.tenantID || row.ArtifactHash != rec.hash)) {
		return false, nil, status.Error(codes.NotFound, "edge request was not found for this recording")
	}
	if err != nil {
		return false, nil, status.Errorf(codes.Unavailable, "read edge request: %v", err)
	}
	resp.EdgeRequestId, resp.EdgeNodeId = requestID, row.NodeID
	if row.Error != "" {
		return false, nil, status.Errorf(codes.FailedPrecondition, "node %s could not list the recording's files: %s", row.NodeID, row.Error)
	}
	if !row.ReportedAt.Valid {
		if time.Since(row.CreatedAt) > segmentRepairEdgeTimeout {
			return false, nil, status.Errorf(codes.DeadlineExceeded, "node %s did not report its files within %s", row.NodeID, segmentRepairEdgeTimeout)
		}
		resp.EdgePending = true
		return true, nil, nil
	}
	var files []segmentRepairEdgeFile
	if err = json.Unmarshal(row.Files, &files); err != nil {
		return false, nil, status.Errorf(codes.Internal, "read node listing: %v", err)
	}
	return false, files, nil
}

// segmentRepairChapters lists the recording's chapters. A chapter whose
// published media the ledger cannot supply carries the stored rows its media
// lacks; only a splice of its published file adds them.
func segmentRepairChapters(ctx context.Context, q *foghorndb.Queries, rec segmentRepairRecording) ([]*foghornpb.DVRSegmentRepairChapter, error) {
	rows, err := q.ListDVRSegmentRepairChapters(ctx, foghorndb.ListDVRSegmentRepairChaptersParams{TenantID: rec.tenantID, ArtifactHash: rec.hash})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read chapters: %v", err)
	}
	shortfalls, err := ListDVRChapterShortfallsOn(ctx, db, rec.tenantID, rec.hash)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read chapter ledger supply: %v", err)
	}
	spliced := map[string]bool{}
	shortfall := map[string]string{}
	restore := map[string]string{}
	unrecorded := map[string]string{}
	ids := make([]string, 0, len(shortfalls))
	for _, c := range shortfalls {
		spliced[c.ChapterID] = true
		shortfall[c.ChapterID] = c.Reason
		restore[c.ChapterID] = c.RestoreAttemptID
		unrecorded[c.ChapterID] = c.UnrecordedRestoreAttemptID
		ids = append(ids, c.ChapterID)
	}
	ledger := map[string][]*foghornpb.DVRSegmentRepairRow{}
	if len(ids) > 0 {
		rows, ledgerErr := q.ListDVRChapterLedgerRows(ctx, foghorndb.ListDVRChapterLedgerRowsParams{TenantID: rec.tenantID, ArtifactHash: rec.hash, ChapterIds: ids})
		if ledgerErr != nil {
			return nil, status.Errorf(codes.Unavailable, "read chapter ledger rows: %v", ledgerErr)
		}
		for _, r := range rows {
			row := &foghornpb.DVRSegmentRepairRow{SegmentName: r.SegmentName, MediaStartMs: r.MediaStartMs, MediaEndMs: r.MediaEndMs, Reclaimed: r.Reclaimed}
			// A stored copy is offered for the CLI to compare with the file.
			if r.StoredKey != "" {
				if row.DownloadUrl, err = s3Client.GeneratePresignedGET(r.StoredKey, segmentRepairURLTTL); err != nil {
					return nil, status.Errorf(codes.Unavailable, "presign %s: %v", r.SegmentName, err)
				}
			}
			ledger[r.ChapterID] = append(ledger[r.ChapterID], row)
		}
	}
	lacking, err := q.ListDVRSegmentsLackedByPublishedChapters(ctx, foghorndb.ListDVRSegmentsLackedByPublishedChaptersParams{TenantID: rec.tenantID, ArtifactHash: rec.hash})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read segments the chapters lack: %v", err)
	}
	byChapter := map[string][]*foghornpb.DVRSegmentRepairRow{}
	for _, l := range lacking {
		if !spliced[l.ChapterID] {
			continue
		}
		url, urlErr := s3Client.GeneratePresignedGET(l.S3Key, segmentRepairURLTTL)
		if urlErr != nil {
			return nil, status.Errorf(codes.Unavailable, "presign %s: %v", l.SegmentName, urlErr)
		}
		byChapter[l.ChapterID] = append(byChapter[l.ChapterID], &foghornpb.DVRSegmentRepairRow{
			SegmentName: l.SegmentName, MediaStartMs: l.MediaStartMs, MediaEndMs: l.MediaEndMs, DownloadUrl: url, Repaired: l.Repaired,
		})
	}
	out := make([]*foghornpb.DVRSegmentRepairChapter, 0, len(rows))
	for _, c := range rows {
		out = append(out, &foghornpb.DVRSegmentRepairChapter{
			ChapterId: c.ChapterID, PlaybackId: c.PlaybackID, PlaybackArtifactHash: c.PlaybackArtifactHash, State: c.State,
			StartMs: c.StartMs, EndMs: c.EndMs, ActualMediaStartMs: c.ActualMediaStartMs, ActualMediaEndMs: c.ActualMediaEndMs,
			DurationMs: c.DurationMs, Lacking: byChapter[c.ChapterID], RebuiltFromPublished: spliced[c.ChapterID],
			LedgerShortfall: shortfall[c.ChapterID], RestoreAttemptId: restore[c.ChapterID],
			UnrecordedRestoreAttemptId: unrecorded[c.ChapterID], Ledger: ledger[c.ChapterID],
		})
	}
	return out, nil
}

// CommitDVRSegmentRepair answers foghornpb.DVRControlService.CommitDVRSegmentRepair.
// Every segment is checked before any row is written: storage holds its
// object with the planned size; a segment without a row fills, together with
// the ledger's rows, whole gaps without overlap (dvrpolicy.CheckPlacements);
// a segment of a lost_local row matches that row's timing within
// dvrpolicy.SegmentFitToleranceMs. The rows are written by
// StoreArrivedDVRSegmentsTx and the chapters rebuilt by
// RebuildChaptersForArrivedDVRSegments. A segment whose row already holds
// media with the same timing is skipped, so a repeated commit changes nothing.
func CommitDVRSegmentRepair(ctx context.Context, req *foghornpb.CommitDVRSegmentRepairRequest, actor string) (*foghornpb.CommitDVRSegmentRepairResponse, error) {
	rec, err := loadSegmentRepairRecording(ctx, req.GetTenantId(), req.GetDvrHash())
	if err != nil {
		return nil, err
	}
	segments := req.GetSegments()
	if len(segments) == 0 || len(segments) > segmentRepairMaxFiles {
		return nil, status.Errorf(codes.InvalidArgument, "a repair adds 1 to %d segments", segmentRepairMaxFiles)
	}
	q := foghorndb.New(db)
	source, sourceNode := "folder", ""
	edgeStored := map[string]int64{}
	if req.GetFromEdge() {
		row, rowErr := q.GetDVRSegmentRepairEdgeRequest(ctx, req.GetEdgeRequestId())
		if rowErr != nil || row.TenantID != rec.tenantID || row.ArtifactHash != rec.hash || !row.ReportedAt.Valid {
			return nil, status.Error(codes.FailedPrecondition, "the edge request is not reported for this recording")
		}
		var files []segmentRepairEdgeFile
		if err = json.Unmarshal(row.Files, &files); err != nil {
			return nil, status.Errorf(codes.Internal, "read node listing: %v", err)
		}
		for _, f := range files {
			if f.State == "stored" {
				edgeStored[f.Name] = f.Size
			}
		}
		source, sourceNode = "edge", row.NodeID
	}
	names := make([]string, 0, len(segments))
	seen := map[string]bool{}
	for _, s := range segments {
		name := s.GetSegmentName()
		if !dvrpolicy.ValidSegmentName(name) || seen[name] || s.GetSizeBytes() <= 0 || s.GetDurationMs() <= 0 ||
			s.GetMediaEndMs() != s.GetMediaStartMs()+s.GetDurationMs() || s.GetMediaStartMs() < unixEpochMsFloor {
			return nil, status.Errorf(codes.InvalidArgument, "invalid segment %.200q", name)
		}
		if size, ok := edgeStored[name]; req.GetFromEdge() && (!ok || size != s.GetSizeBytes()) {
			return nil, status.Errorf(codes.FailedPrecondition, "the node did not store %s with %d bytes", name, s.GetSizeBytes())
		}
		seen[name] = true
		names = append(names, name)
	}
	existing, err := segmentRepairRows(ctx, q, rec, names)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read ledger: %v", err)
	}
	var add []*foghornpb.DVRSegmentRepairPlacement
	var placed []dvrpolicy.LedgerSpan
	lo, hi := int64(1<<62), int64(0)
	var absent []*foghornpb.DVRSegmentRepairPlacement
	var keys []string
	for _, s := range segments {
		row, ok := existing[s.GetSegmentName()]
		if ok && (!withinSegmentFit(row.MediaStartMs, s.GetMediaStartMs()) || !withinSegmentFit(row.MediaEndMs, s.GetMediaEndMs()) ||
			!withinSegmentFit(row.DurationMs, s.GetDurationMs())) {
			return nil, status.Errorf(codes.FailedPrecondition, "%s: its %s ledger row runs %s - %s (%d ms), the copy %s - %s (%d ms)",
				s.GetSegmentName(), row.Status, dvrpolicy.WallTime(row.MediaStartMs), dvrpolicy.WallTime(row.MediaEndMs), row.DurationMs,
				dvrpolicy.WallTime(s.GetMediaStartMs()), dvrpolicy.WallTime(s.GetMediaEndMs()), s.GetDurationMs())
		}
		if ok && row.Status != "lost_local" {
			continue
		}
		absent, keys = append(absent, s), append(keys, rec.key(s.GetSegmentName()))
	}
	objects := storedSizes(ctx, keys)
	for i, s := range absent {
		if objects[i].err != nil {
			return nil, status.Errorf(codes.Unavailable, "read storage for %s: %v", s.GetSegmentName(), objects[i].err)
		}
		if !objects[i].exists || objects[i].size != s.GetSizeBytes() {
			return nil, status.Errorf(codes.FailedPrecondition, "storage does not hold %s with %d bytes", s.GetSegmentName(), s.GetSizeBytes())
		}
		add = append(add, s)
		if _, ok := existing[s.GetSegmentName()]; !ok {
			placed = append(placed, dvrpolicy.LedgerSpan{Name: s.GetSegmentName(), StartMs: s.GetMediaStartMs(), EndMs: s.GetMediaEndMs()})
			lo, hi = min(lo, s.GetMediaStartMs()), max(hi, s.GetMediaEndMs())
		}
	}
	if len(add) == 0 {
		return &foghornpb.CommitDVRSegmentRepairResponse{}, nil
	}
	if len(placed) > 0 {
		rows, rangeErr := ListDVRSegmentsForRange(ctx, rec.hash, lo-segmentRepairRangeMarginMs, hi+segmentRepairRangeMarginMs)
		if rangeErr != nil {
			return nil, status.Errorf(codes.Unavailable, "read ledger: %v", rangeErr)
		}
		spans := make([]dvrpolicy.LedgerSpan, len(rows))
		for i, r := range rows {
			spans[i] = dvrpolicy.LedgerSpan{Name: r.SegmentName, StartMs: r.MediaStartMs, EndMs: r.MediaEndMs}
		}
		if refused := dvrpolicy.CheckPlacements(spans, placed); len(refused) > 0 {
			reasons := make([]string, len(refused))
			for i, r := range refused {
				reasons[i] = r.Name + ": " + r.Reason
			}
			return nil, status.Errorf(codes.FailedPrecondition, "segments do not fill ledger gaps: %s", strings.Join(reasons, "; "))
		}
	}

	arrived := make([]ArrivedDVRSegment, len(add))
	for i, s := range add {
		arrived[i] = ArrivedDVRSegment{
			SegmentName: s.GetSegmentName(), MediaStartMs: s.GetMediaStartMs(), MediaEndMs: s.GetMediaEndMs(), DurationMs: s.GetDurationMs(),
			SizeBytes: s.GetSizeBytes(), S3Key: rec.key(s.GetSegmentName()), Stored: true, NodeID: sourceNode,
		}
	}
	repairID := uuid.NewString()
	var result ArrivedDVRSegmentsResult
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		qtx := foghorndb.New(tx)
		if _, lockErr := qtx.LockDVRSegmentParent(ctx, foghorndb.LockDVRSegmentParentParams{ArtifactHash: rec.hash, TenantID: rec.tenantID}); lockErr != nil {
			return fmt.Errorf("lock recording: %w", lockErr)
		}
		var storeErr error
		if result, storeErr = StoreArrivedDVRSegmentsTx(ctx, tx, rec.tenantID, rec.hash, arrived); storeErr != nil {
			return storeErr
		}
		if len(result.Refused) > 0 {
			reasons := make([]string, 0, len(result.Refused))
			for name, reason := range result.Refused {
				reasons = append(reasons, name+": "+reason.Error())
			}
			sort.Strings(reasons)
			return status.Errorf(codes.Aborted, "the ledger changed during the repair; run it again (%s)", strings.Join(reasons, "; "))
		}
		changed := append(append([]string(nil), result.Inserted...), result.Restored...)
		if len(changed) == 0 {
			return nil
		}
		sequences := make([]int64, len(changed))
		var filled int64
		durations := map[string]int64{}
		for _, a := range arrived {
			durations[a.SegmentName] = a.DurationMs
		}
		for i, name := range changed {
			sequences[i] = result.Sequences[name]
			filled += durations[name]
		}
		return qtx.RecordOperatorDVRSegmentRepair(ctx, foghorndb.RecordOperatorDVRSegmentRepairParams{
			RepairID: repairID, TenantID: rec.tenantID, ArtifactHash: rec.hash, ActorUserID: actor, Source: source,
			SourceNodeID: sourceNode, SegmentNames: changed, SegmentSequences: sequences, FilledMs: filled,
		})
	})
	if err != nil {
		if _, ok := status.FromError(err); ok && status.Code(err) != codes.Unknown {
			return nil, err
		}
		return nil, status.Errorf(codes.Unavailable, "store segments: %v", err)
	}
	if len(result.Inserted)+len(result.Restored) == 0 {
		return &foghornpb.CommitDVRSegmentRepairResponse{}, nil
	}
	resp := &foghornpb.CommitDVRSegmentRepairResponse{RepairId: repairID, Inserted: result.Inserted, Restored: result.Restored}

	// Chapters the ledger can rebuild are finalized again by the normal path;
	// a chapter whose published media it cannot supply is listed by the next
	// plan with the rows its media lacks, and the CLI splices them in.
	rebuilt, err := RebuildChaptersForArrivedDVRSegments(ctx, rec.tenantID, rec.hash, result.Stored)
	if err != nil {
		return resp, status.Errorf(codes.Unavailable, "segments stored; rebuild chapters: %v", err)
	}
	for _, c := range rebuilt.Requeued {
		resp.RequeuedChapterIds = append(resp.RequeuedChapterIds, c.ChapterID)
	}
	for _, c := range rebuilt.Splice {
		resp.SpliceChapterIds = append(resp.SpliceChapterIds, c.ChapterID)
	}
	return resp, nil
}

// SettleDVRSegmentRepairChapter answers
// foghornpb.DVRControlService.SettleDVRSegmentRepairChapter. The chapter must
// lack stored segments while its ledger cannot supply its published media
// (ListDVRChaptersAwaitingSplice), and its playback artifact's media must be
// published by the named operator restore, its latest committed one, after
// every named segment was stored; the
// segments are then held by the chapter, so they are reclaimed as reclaim
// would: object deleted, row reclaimed.
func SettleDVRSegmentRepairChapter(ctx context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	rec, err := loadSegmentRepairRecording(ctx, req.GetTenantId(), req.GetDvrHash())
	if err != nil {
		return nil, err
	}
	names, covered := req.GetSegmentNames(), req.GetCoveredSegmentNames()
	// A settle naming no row records that the restored media holds none.
	if req.GetChapterId() == "" || len(names) > segmentRepairMaxFiles || len(covered) > segmentRepairMaxFiles {
		return nil, status.Error(codes.InvalidArgument, "a chapter is required, and at most the repair limit of segments")
	}
	if _, parseErr := uuid.Parse(req.GetRestoreAttemptId()); parseErr != nil {
		return nil, status.Error(codes.InvalidArgument, "the restore that published the rebuilt media is required")
	}
	chapter, err := checkSettlePublication(ctx, foghorndb.New(db), rec, req)
	if err != nil {
		return nil, err
	}
	if !chapter.RestoreSegmentRepair && req.GetMediaEndMs() <= req.GetMediaStartMs() {
		return nil, status.Error(codes.InvalidArgument, "a settle of a plain restore needs the media span its probe measured")
	}
	if len(names) > 0 {
		splice, spliceErr := ListDVRChaptersAwaitingSplice(ctx, rec.tenantID, rec.hash)
		if spliceErr != nil {
			return nil, status.Errorf(codes.Unavailable, "read chapter ledger supply: %v", spliceErr)
		}
		if !slices.ContainsFunc(splice, func(c DVRChapterAwaitingSplice) bool { return c.ChapterID == req.GetChapterId() }) {
			return nil, status.Errorf(codes.FailedPrecondition,
				"chapter is %s and lacks no stored segment its ledger cannot rebuild; only such a chapter's media is rebuilt by the operator", chapter.State)
		}
	}
	if settleChecked != nil {
		settleChecked()
	}

	// The rows are marked under the row lock a restore commit takes on the
	// playback artifact, after checking the publication again under it: no
	// restore of the chapter commits between that check and the marking. The
	// same transaction queues the objects for the staging cleanup worker,
	// which retries a failed delete; a restore committed later replaces media
	// that held the segments when they were settled.
	var keys []string
	var reclaimed int64
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		keys, reclaimed = nil, 0
		qtx := foghorndb.New(tx)
		if _, lockErr := qtx.LockDVRChapterPlaybackArtifact(ctx, foghorndb.LockDVRChapterPlaybackArtifactParams{
			ArtifactHash: chapter.PlaybackArtifactHash, TenantID: rec.tenantID,
		}); lockErr != nil {
			return lockErr
		}
		locked, checkErr := checkSettlePublication(ctx, qtx, rec, req)
		if checkErr != nil {
			return checkErr
		}
		var stored []foghorndb.ListStoredDVRSegmentsInRangeRow
		if len(names) > 0 {
			var readErr error
			if stored, readErr = qtx.ListStoredDVRSegmentsInRange(ctx, foghorndb.ListStoredDVRSegmentsInRangeParams{
				ArtifactHash: rec.hash, SegmentNames: names, StartMs: locked.StartMs, EndMs: locked.EndMs,
			}); readErr != nil {
				return readErr
			}
			if len(stored) == 0 {
				return nil
			}
		}
		settle := make([]string, 0, len(stored))
		for _, s := range stored {
			if !s.UploadedAt.Valid || !locked.PublishedAt.After(s.UploadedAt.Time) {
				return status.Errorf(codes.FailedPrecondition, "the chapter's media was not published after %s was stored", s.SegmentName)
			}
			keys = append(keys, s.S3Key)
			settle = append(settle, s.SegmentName)
		}
		// The provenance is judged first, against the columns before the settle.
		// A plain restore's file replaces the recorded span with its own.
		var spanStart, spanEnd sql.NullInt64
		if !locked.RestoreSegmentRepair {
			spanStart = sql.NullInt64{Int64: req.GetMediaStartMs(), Valid: true}
			spanEnd = sql.NullInt64{Int64: req.GetMediaEndMs(), Valid: true}
		}
		if markErr := qtx.RecordRepairedChapterProvenance(ctx, foghorndb.RecordRepairedChapterProvenanceParams{
			TenantID: rec.tenantID, RestoreAttemptID: req.GetRestoreAttemptId(), ArtifactHash: rec.hash,
			ChapterID: req.GetChapterId(), SegmentNames: settle, CoveredNames: covered,
			MediaStartMs: spanStart, MediaEndMs: spanEnd,
		}); markErr != nil {
			return markErr
		}
		if markErr := qtx.RecordRestoreProvenance(ctx, foghorndb.RecordRestoreProvenanceParams{
			TenantID: rec.tenantID, PlaybackArtifactHash: chapter.PlaybackArtifactHash, AttemptID: req.GetRestoreAttemptId(),
		}); markErr != nil {
			return markErr
		}
		if len(settle) == 0 {
			return nil
		}
		if markErr := EnqueueStagingCleanupsTx(ctx, tx, keys); markErr != nil {
			return markErr
		}
		var markErr error
		if reclaimed, markErr = qtx.MarkRepairedDVRSegmentsReclaimed(ctx, foghorndb.MarkRepairedDVRSegmentsReclaimedParams{ArtifactHash: rec.hash, SegmentNames: settle}); markErr != nil {
			return markErr
		}
		if markErr = qtx.RecordRepairSettledRestore(ctx, foghorndb.RecordRepairSettledRestoreParams{
			TenantID: rec.tenantID, ArtifactHash: rec.hash, AttemptID: req.GetRestoreAttemptId(), SegmentNames: settle,
		}); markErr != nil {
			return markErr
		}
		if markErr = qtx.RecordRepairedChapterRebuilt(ctx, foghorndb.RecordRepairedChapterRebuiltParams{
			Added: int32(reclaimed), HasGaps: req.GetRemainingGaps() > 0, ArtifactHash: rec.hash, ChapterID: req.GetChapterId(), //nolint:gosec // bounded by segmentRepairMaxFiles
		}); markErr != nil {
			return markErr
		}
		return qtx.RecordOperatorDVRSegmentRepairChapter(ctx, foghorndb.RecordOperatorDVRSegmentRepairChapterParams{
			ChapterID: req.GetChapterId(), TenantID: rec.tenantID, ArtifactHash: rec.hash, SegmentNames: settle,
		})
	})
	if err != nil {
		if st, ok := status.FromError(err); ok {
			return nil, st.Err()
		}
		return nil, status.Errorf(codes.Unavailable, "settle segments: %v", err)
	}
	return &foghornpb.SettleDVRSegmentRepairChapterResponse{Reclaimed: reclaimed}, nil
}

// settleChecked, when set, runs after a settle's first check of the
// publication and before it takes the playback artifact's lock.
var settleChecked func()

// checkSettlePublication reads the chapter and refuses a settle whose named
// restore is not the latest committed restore of the chapter's media or was
// not published by a segment repair.
func checkSettlePublication(ctx context.Context, q *foghorndb.Queries, rec segmentRepairRecording, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (foghorndb.GetChapterRepairPublicationRow, error) {
	chapter, err := q.GetChapterRepairPublication(ctx, foghorndb.GetChapterRepairPublicationParams{TenantID: rec.tenantID, ArtifactHash: rec.hash, ChapterID: req.GetChapterId()})
	if errors.Is(err, sql.ErrNoRows) {
		return chapter, status.Error(codes.NotFound, "chapter was not found in this recording")
	}
	if err != nil {
		return chapter, status.Errorf(codes.Unavailable, "read chapter: %v", err)
	}
	// A settle that names no stored copy to delete only records what the
	// media holds, so it may name a plain restore; one that deletes copies
	// needs media a segment repair built with them.
	if chapter.RestoreAttemptID != req.GetRestoreAttemptId() || (len(req.GetSegmentNames()) > 0 && !chapter.RestoreSegmentRepair) {
		return chapter, status.Error(codes.FailedPrecondition,
			"the named restore is not the latest committed restore of the chapter's media published by a segment repair, so that media may not hold the segments")
	}
	return chapter, nil
}

// SendDVRRepairList asks a node to list a recording's segment files, relaying
// to the replica that holds the node's stream when this one does not.
func SendDVRRepairList(nodeID string, req *ipcpb.DVRRepairListRequest) error {
	err := SendLocalDVRRepairList(nodeID, req)
	if nodeID == "" || !shouldRelay(nodeID, err) {
		return err
	}
	if commandRelay == nil {
		return ErrNotConnected
	}
	return relayFailure(err, commandRelay.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: nodeID,
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrRepairList{DvrRepairList: req},
	}))
}

// SendLocalDVRRepairList delivers a DVRRepairListRequest on this replica's
// stream for nodeID, or returns ErrNotConnected.
func SendLocalDVRRepairList(nodeID string, req *ipcpb.DVRRepairListRequest) error {
	if nodeID == "" {
		return ErrNotConnected
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return ErrNotConnected
	}
	return c.stream.Send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrRepairListRequest{DvrRepairListRequest: req}})
}

// segmentRepairReportTimeout bounds the handling of one node report.
const segmentRepairReportTimeout = 2 * time.Minute

// processDVRRepairFiles records a node's listing for an edge request it was
// sent, and orders the upload of the files whose row is absent or lost_local
// and that storage does not already hold with their size.
func processDVRRepairFiles(msg *ipcpb.DVRRepairFiles, nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), segmentRepairReportTimeout)
	defer cancel()
	log := logger.WithFields(logging.Fields{"dvr_hash": msg.GetDvrHash(), "node_id": nodeID, "request_id": msg.GetRequestId()})
	if db == nil || s3Client == nil {
		return
	}
	q := foghorndb.New(db)
	row, err := q.GetDVRSegmentRepairEdgeRequest(ctx, msg.GetRequestId())
	if err != nil || row.NodeID != nodeID || row.ArtifactHash != msg.GetDvrHash() || row.ReportedAt.Valid {
		log.WithError(err).Warn("Ignoring DVR repair file listing: no open request of this node for the recording")
		return
	}
	rec, err := loadSegmentRepairRecording(ctx, row.TenantID, row.ArtifactHash)
	record := func(files []segmentRepairEdgeFile, failure string, reported bool) {
		body, _ := json.Marshal(files) //nolint:errcheck // a slice of plain structs always encodes
		if _, setErr := q.SetDVRSegmentRepairEdgeFiles(ctx, foghorndb.SetDVRSegmentRepairEdgeFilesParams{
			Files: body, Error: failure, Reported: reported, RequestID: row.RequestID, ArtifactHash: row.ArtifactHash, NodeID: nodeID,
		}); setErr != nil {
			log.WithError(setErr).Warn("Failed to record DVR repair file listing")
		}
	}
	if err != nil {
		record(nil, err.Error(), true)
		return
	}
	if msg.GetError() != "" {
		record(nil, msg.GetError(), true)
		return
	}
	names, files := segmentRepairListedFiles(msg.GetFiles())
	existing, err := segmentRepairRows(ctx, q, rec, names)
	if err != nil {
		record(nil, "read ledger: "+err.Error(), true)
		return
	}
	order := &ipcpb.DVRRepairUploadOrder{RequestId: row.RequestID, DvrHash: rec.hash}
	var lookup []int
	var keys []string
	for i := range files {
		f := &files[i]
		if ledgerRow, ok := existing[f.Name]; ok {
			if ledgerRow.Status != "lost_local" {
				f.State = "in_ledger"
				continue
			}
			f.Lost = &segmentRepairLostRow{MediaStartMs: ledgerRow.MediaStartMs, MediaEndMs: ledgerRow.MediaEndMs, DurationMs: ledgerRow.DurationMs}
		}
		lookup, keys = append(lookup, i), append(keys, rec.key(f.Name))
	}
	objects := storedSizes(ctx, keys)
	for j, i := range lookup {
		f := &files[i]
		if o := objects[j]; o.err == nil && o.exists && o.size == f.Size {
			f.State = "stored"
			continue
		}
		url, urlErr := s3Client.GeneratePresignedPUT(rec.key(f.Name), segmentRepairURLTTL)
		if urlErr != nil {
			f.State, f.Error = "failed", "presign: "+urlErr.Error()
			continue
		}
		f.State = "uploading"
		order.Uploads = append(order.Uploads, &ipcpb.DVRRepairUpload{SegmentName: f.Name, PresignedPutUrl: url})
	}
	record(files, "", len(order.Uploads) == 0)
	if len(order.Uploads) == 0 {
		return
	}
	if err = stream.Send(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrRepairUploadOrder{DvrRepairUploadOrder: order}}); err != nil {
		log.WithError(err).Warn("Failed to send DVR repair upload order")
	}
}

// segmentRepairListedFiles keeps the files of a node's listing that can be
// repair candidates: valid segment names of a positive size, each name once,
// at most segmentRepairMaxFiles of them. The commit refuses a repair that
// holds two candidates of one name.
func segmentRepairListedFiles(listed []*ipcpb.DVRRepairFile) ([]string, []segmentRepairEdgeFile) {
	var names []string
	var files []segmentRepairEdgeFile
	seen := make(map[string]bool, len(listed))
	for _, f := range listed {
		if !dvrpolicy.ValidSegmentName(f.GetSegmentName()) || f.GetSizeBytes() <= 0 || seen[f.GetSegmentName()] || len(files) >= segmentRepairMaxFiles {
			continue
		}
		seen[f.GetSegmentName()] = true
		names = append(names, f.GetSegmentName())
		files = append(files, segmentRepairEdgeFile{Name: f.GetSegmentName(), Size: f.GetSizeBytes()})
	}
	return names, files
}

// processDVRRepairUploadResult records how a node's repair uploads ended. An
// upload counts as stored only when storage holds the object with the size
// the node listed.
func processDVRRepairUploadResult(msg *ipcpb.DVRRepairUploadResult, nodeID string, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), segmentRepairReportTimeout)
	defer cancel()
	log := logger.WithFields(logging.Fields{"dvr_hash": msg.GetDvrHash(), "node_id": nodeID, "request_id": msg.GetRequestId()})
	if db == nil || s3Client == nil {
		return
	}
	q := foghorndb.New(db)
	row, err := q.GetDVRSegmentRepairEdgeRequest(ctx, msg.GetRequestId())
	if err != nil || row.NodeID != nodeID || row.ArtifactHash != msg.GetDvrHash() || row.ReportedAt.Valid {
		log.WithError(err).Warn("Ignoring DVR repair upload result: no open request of this node for the recording")
		return
	}
	rec, err := loadSegmentRepairRecording(ctx, row.TenantID, row.ArtifactHash)
	if err != nil {
		log.WithError(err).Warn("Ignoring DVR repair upload result: recording unavailable")
		return
	}
	var files []segmentRepairEdgeFile
	if err = json.Unmarshal(row.Files, &files); err != nil {
		log.WithError(err).Warn("Ignoring DVR repair upload result: unreadable listing")
		return
	}
	outcomes := map[string]*ipcpb.DVRRepairUploadOutcome{}
	for _, o := range msg.GetOutcomes() {
		outcomes[o.GetSegmentName()] = o
	}
	var lookup []int
	var keys []string
	for i := range files {
		f := &files[i]
		if f.State != "uploading" {
			continue
		}
		o := outcomes[f.Name]
		switch {
		case o == nil:
			f.State, f.Error = "failed", "the node reported no upload"
		case o.GetError() != "":
			f.State, f.Error = "failed", o.GetError()
		default:
			lookup, keys = append(lookup, i), append(keys, rec.key(f.Name))
		}
	}
	objects := storedSizes(ctx, keys)
	for j, i := range lookup {
		f := &files[i]
		if o := objects[j]; o.err != nil || !o.exists || o.size != f.Size {
			f.State, f.Error = "failed", fmt.Sprintf("storage does not hold %d bytes after the upload", f.Size)
		} else {
			f.State = "stored"
		}
	}
	body, _ := json.Marshal(files) //nolint:errcheck // a slice of plain structs always encodes
	if _, err = q.SetDVRSegmentRepairEdgeUploads(ctx, foghorndb.SetDVRSegmentRepairEdgeUploadsParams{
		Files: body, RequestID: row.RequestID, ArtifactHash: row.ArtifactHash, NodeID: nodeID,
	}); err != nil {
		log.WithError(err).Warn("Failed to record DVR repair upload result")
	}
}

// unrecordedRestoreListDefault and unrecordedRestoreListMax bound one listing
// of ListUnrecordedRestoreChapters.
const (
	unrecordedRestoreListDefault = 100
	unrecordedRestoreListMax     = 1000
)

// ListUnrecordedRestoreChapters answers
// foghornpb.DVRControlService.ListUnrecordedRestoreChapters: the cell's
// chapters whose media an operator restore replaced while no settle recorded
// which segments the restored file holds, newest restore first.
func ListUnrecordedRestoreChapters(ctx context.Context, req *foghornpb.ListUnrecordedRestoreChaptersRequest) (*foghornpb.ListUnrecordedRestoreChaptersResponse, error) {
	if db == nil {
		return nil, status.Error(codes.Unavailable, "database unavailable")
	}
	limit := req.GetLimit()
	if limit <= 0 {
		limit = unrecordedRestoreListDefault
	}
	limit = min(limit, unrecordedRestoreListMax)
	rows, err := foghorndb.New(db).ListUnrecordedRestoreChapters(ctx, limit+1)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "list chapters with an unrecorded restore: %v", err)
	}
	resp := &foghornpb.ListUnrecordedRestoreChaptersResponse{}
	for i, r := range rows {
		if i == int(limit) {
			resp.Truncated = true
			break
		}
		resp.Chapters = append(resp.Chapters, &foghornpb.UnrecordedRestoreChapter{
			TenantId: r.TenantID, DvrHash: r.DvrHash, ChapterId: r.ChapterID, PlaybackArtifactHash: r.PlaybackArtifactHash,
			RestoredAt: timestamppb.New(r.RestoredAt), RestoredDurationMs: r.RestoredDurationMs,
		})
	}
	return resp, nil
}
