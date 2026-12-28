package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvr"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// chapterFinalizationDeadline is max(2*chapter_duration, 30m) capped at 24h.
// The clamp is what keeps a tiny chapter from getting an unworkably short
// finalize budget and an hours-long chapter from parking forever.
func TestChapterFinalizationDeadline(t *testing.T) {
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	tests := []struct {
		name       string
		start, end int64
		want       time.Duration
	}{
		{"short chapter clamps to min", 0, ms(60 * time.Second), chapterFinalizationMinTimeout},
		{"exactly min boundary", 0, ms(15 * time.Minute), chapterFinalizationMinTimeout},
		{"in range is 2x duration", 0, ms(time.Hour), 2 * time.Hour},
		{"long chapter clamps to max", 0, ms(13 * time.Hour), chapterFinalizationMaxTimeout},
		{"zero duration clamps to min", 5000, 5000, chapterFinalizationMinTimeout},
		{"negative duration clamps to min", ms(time.Hour), 0, chapterFinalizationMinTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chapterFinalizationDeadline(control.DVRChapterRow{StartMs: tt.start, EndMs: tt.end})
			if got != tt.want {
				t.Errorf("deadline = %v, want %v", got, tt.want)
			}
		})
	}
}

// dvr.ChapterArtifactHash must be deterministic (retries point at the same
// artifact row by construction) and namespaced by the "dvr_chapter:" prefix so
// it can't collide with a bare sha256 of some other id.
func TestChapterPlaybackArtifactHash(t *testing.T) {
	const id = "chapter-abc"
	h1 := dvr.ChapterArtifactHash(id)
	h2 := dvr.ChapterArtifactHash(id)

	if h1 != h2 {
		t.Errorf("not deterministic: %q != %q", h1, h2)
	}
	if len(h1) != 32 {
		t.Errorf("hash length = %d, want 32", len(h1))
	}
	if dvr.ChapterArtifactHash("chapter-xyz") == h1 {
		t.Error("distinct chapter ids must produce distinct hashes")
	}

	// The salt is load-bearing: the hash must not equal a raw sha256 of the
	// chapter id, or a caller hashing the id directly could collide with it.
	raw := sha256.Sum256([]byte(id))
	if h1 == hex.EncodeToString(raw[:])[:32] {
		t.Error("hash must include the dvr_chapter: salt, not a bare sha256(id)")
	}
}

func TestBuildSegmentRefs_StatusRouting(t *testing.T) {
	// Fake the S3 signer so we can route by status without a live signer.
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(_ context.Context, key string) (string, error) {
		return "https://s3.example/" + key, nil
	}

	q := &ChapterFinalizationQueue{}
	rows := []control.DVRSegmentRow{
		{SegmentName: "s0", Sequence: 0, Status: "pending", NodeID: "origin", DurationMs: 2000, MediaStartMs: 0, MediaEndMs: 2000, SizeBytes: sql.NullInt64{Int64: 100, Valid: true}},
		{SegmentName: "s1", Sequence: 1, Status: "uploaded", S3Key: "k1"},
		{SegmentName: "s2", Sequence: 2, Status: "deleted_local", S3Key: "k2"},
		{SegmentName: "s3", Sequence: 3, Status: "lost_local", S3Key: "k3"},
		{SegmentName: "s4", Sequence: 4, Status: "lost_local", S3Key: ""},
		{SegmentName: "s5", Sequence: 5, Status: "reclaimed"}, // missing
	}

	refs, omitted, missing, err := q.buildSegmentRefs(rows, "origin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(refs) != 4 {
		t.Fatalf("got %d refs, want 4 (pending, uploaded, deleted_local, reclaimed)", len(refs))
	}
	if missing != 1 {
		t.Errorf("missing = %d, want 1 (reclaimed)", missing)
	}
	if len(omitted) != 2 || omitted[0] != 3 || omitted[1] != 4 {
		t.Errorf("omitted = %v, want the lost segments [3 4]", omitted)
	}

	// pending: local, no recovery url; field mapping + SizeBytes carried.
	if refs[0].GetPresignedRecoveryUrl() != "" {
		t.Error("pending segment must not get a recovery url")
	}
	if refs[0].DurationMs != 2000 || refs[0].MediaEndMs != 2000 || refs[0].SizeBytes != 100 {
		t.Errorf("pending field mapping wrong: %+v", refs[0])
	}
	// uploaded / deleted_local get a presigned url.
	for _, i := range []int{1, 2} {
		if refs[i].GetPresignedRecoveryUrl() == "" {
			t.Errorf("ref %d (%s) should have a recovery url", i, rows[i].Status)
		}
	}
	if refs[3].GetPresignedRecoveryUrl() != "" {
		t.Error("a reclaimed segment must not get a recovery url")
	}
}

// A segment only the recording node holds can be read only there. Dispatched
// elsewhere, the chapter is finalized without it and remembers it as omitted,
// so the artifact is known to lack it.
func TestBuildSegmentRefs_OmitsLocalOnlySegmentsAwayFromOrigin(t *testing.T) {
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(_ context.Context, key string) (string, error) { return "https://s3.example/" + key, nil }

	q := &ChapterFinalizationQueue{}
	rows := []control.DVRSegmentRow{
		{SegmentName: "s0", Sequence: 0, Status: "uploaded", S3Key: "k0"},
		{SegmentName: "s1", Sequence: 1, Status: "pending"},
		{SegmentName: "s2", Sequence: 2, Status: "failed_upload"},
		{SegmentName: "s3", Sequence: 3, Status: "uploaded", S3Key: "k3"},
	}
	refs, omitted, missing, err := q.buildSegmentRefs(rows, "")
	if err != nil || missing != 0 {
		t.Fatalf("err=%v missing=%d", err, missing)
	}
	if len(refs) != 2 || refs[0].GetSegmentName() != "s0" || refs[1].GetSegmentName() != "s3" {
		t.Fatalf("refs = %+v, want only the stored s0 and s3", refs)
	}
	if len(omitted) != 2 || omitted[0] != 1 || omitted[1] != 2 {
		t.Fatalf("omitted = %v, want [1 2]", omitted)
	}
	if got := refsMaxSequence(refs); got != 3 {
		t.Fatalf("source max sequence = %d, want 3", got)
	}
}

// A recording that moved nodes can hold pending segments on an earlier node.
// The job on the current origin cannot read them, so they are left out rather
// than sent as local refs the node would fail the chapter over. A row from
// before segments carried their node is left out the same way.
func TestBuildSegmentRefs_OmitsPendingSegmentsOfAnotherNode(t *testing.T) {
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(_ context.Context, key string) (string, error) { return "https://s3.example/" + key, nil }

	q := &ChapterFinalizationQueue{}
	rows := []control.DVRSegmentRow{
		{SegmentName: "s0", Sequence: 0, Status: "pending", NodeID: "earlier"},
		{SegmentName: "s1", Sequence: 1, Status: "pending", NodeID: "origin"},
		{SegmentName: "s2", Sequence: 2, Status: "failed_upload"},
	}
	refs, omitted, _, err := q.buildSegmentRefs(rows, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].GetSegmentName() != "s1" {
		t.Fatalf("refs = %+v, want only s1, the segment on the origin", refs)
	}
	if len(omitted) != 2 || omitted[0] != 0 || omitted[1] != 2 {
		t.Fatalf("omitted = %v, want [0 2]", omitted)
	}
	if !hasAwaitedSegment(rows, "origin") {
		t.Fatal("the earlier node's pending segment is awaited")
	}
}

func TestBuildSegmentRefs_SizeBytesGuard(t *testing.T) {
	q := &ChapterFinalizationQueue{}
	rows := []control.DVRSegmentRow{
		{SegmentName: "valid", Status: "pending", NodeID: "origin", SizeBytes: sql.NullInt64{Int64: 512, Valid: true}},
		{SegmentName: "null", Status: "pending", NodeID: "origin", SizeBytes: sql.NullInt64{Valid: false}},
		{SegmentName: "zero", Status: "pending", NodeID: "origin", SizeBytes: sql.NullInt64{Int64: 0, Valid: true}},
	}
	refs, _, _, err := q.buildSegmentRefs(rows, "origin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if refs[0].SizeBytes != 512 {
		t.Errorf("valid size = %d, want 512", refs[0].SizeBytes)
	}
	if refs[1].SizeBytes != 0 || refs[2].SizeBytes != 0 {
		t.Errorf("null/zero size should map to 0, got %d/%d", refs[1].SizeBytes, refs[2].SizeBytes)
	}
}

// The highest-value assertion: a transient presign failure must fail the whole
// ref build (so the dispatcher rolls the chapter back to 'closed' for retry).
// It must NOT be swallowed — a signer blip silently downgraded to a local-miss
// would let the chapter be marked failed_source_missing on a transient.
func TestBuildSegmentRefs_PresignErrorIsRetryable(t *testing.T) {
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(context.Context, string) (string, error) {
		return "", errors.New("signer unavailable")
	}

	q := &ChapterFinalizationQueue{}
	rows := []control.DVRSegmentRow{
		{SegmentName: "s1", Status: "uploaded", S3Key: "k1"},
	}
	refs, _, _, err := q.buildSegmentRefs(rows, "origin")
	if err == nil {
		t.Fatal("a presign failure must surface as an error, not a silent local-miss")
	}
	if refs != nil {
		t.Errorf("refs must be nil on presign failure, got %v", refs)
	}
}

// A lost segment, at the tail or inside the chapter, is a gap in the chapter:
// it is left out and requests no recovery URL, and the chapter does not fail.
func TestBuildSegmentRefs_LostSegmentsAreGaps(t *testing.T) {
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presigned := 0
	presignArtifactGET = func(_ context.Context, key string) (string, error) {
		presigned++
		return "https://s3.example/" + key, nil
	}

	q := &ChapterFinalizationQueue{}
	rows := []control.DVRSegmentRow{
		{SegmentName: "s0", Sequence: 0, Status: "uploaded", S3Key: "k0", DurationMs: 2000, MediaStartMs: 0, MediaEndMs: 2000},
		{SegmentName: "s1", Sequence: 1, Status: "lost_local", S3Key: "k1", DurationMs: 2000, MediaStartMs: 2000, MediaEndMs: 4000},
		{SegmentName: "s2", Sequence: 2, Status: "pending", NodeID: "origin", DurationMs: 2000, MediaStartMs: 4000, MediaEndMs: 6000},
		{SegmentName: "s3", Sequence: 3, Status: "lost_local", S3Key: "k3", DurationMs: 2000, MediaStartMs: 6000, MediaEndMs: 8000},
	}

	refs, omitted, missing, err := q.buildSegmentRefs(rows, "origin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if missing != 0 {
		t.Errorf("missing = %d, want 0", missing)
	}
	if len(refs) != 2 || refs[0].GetSegmentName() != "s0" || refs[1].GetSegmentName() != "s2" {
		t.Fatalf("refs = %+v, want s0 and s2", refs)
	}
	if len(omitted) != 2 || omitted[0] != 1 || omitted[1] != 3 {
		t.Fatalf("omitted = %v, want [1 3]", omitted)
	}
	if presigned != 1 {
		t.Errorf("presigned = %d, want 1; lost segments must not request recovery URLs", presigned)
	}
}

// recordingOriginProcessing mirrors routeProcessingJob eligibility: the queue
// sends a chapter to its recording origin only when that node is alive,
// healthy, processing-capable, in the recording's origin cluster (the only
// nodes that may store the chapter), and has a free transcode slot. An origin that
// could run it but has no free slot is full, and the chapter waits for it
// instead of going to another node.
func TestRecordingOriginProcessing(t *testing.T) {
	// These cases seed an alive, processing-capable node into the shared
	// default manager. Leave a fresh empty manager behind (runs last, after
	// every subtest's own cleanup) so a leftover alive node can't leak into
	// later tests in the package — the processing dispatcher selects alive
	// processing-capable nodes and would route to a phantom.
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })

	tests := []struct {
		name       string
		setup      func(sm *state.StreamStateManager)
		query      string
		wantUsable bool
		wantFull   bool
	}{
		{
			name:  "empty node id",
			setup: func(*state.StreamStateManager) {},
			query: "",
		},
		{
			name:  "node not present",
			setup: func(*state.StreamStateManager) {},
			query: "node-x",
		},
		{
			name: "alive but not processing-capable",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", true)
				setNodeProcessing(sm, "node-1", false, 4, 0)
			},
			query: "node-1",
		},
		{
			name: "alive, capable, but no free slot",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", true)
				setNodeProcessing(sm, "node-1", true, 2, 2)
			},
			query:    "node-1",
			wantFull: true,
		},
		{
			name: "unhealthy node is not alive",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", false)
				setNodeProcessing(sm, "node-1", true, 4, 0)
			},
			query: "node-1",
		},
		{
			name: "alive, capable, free slot",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", true)
				setNodeProcessing(sm, "node-1", true, 4, 1)
			},
			query:      "node-1",
			wantUsable: true,
		},
		{
			name: "alive, capable, free slot, outside the recording's origin cluster",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", true)
				setNodeProcessing(sm, "node-1", true, 4, 1)
				sm.SetNodeConnectionInfo(context.Background(), "node-1", "", "", "byoc-cluster", nil)
			},
			query: "node-1",
		},
		{
			name: "no reported slot total is bounded, not unbounded",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", true)
				setNodeProcessing(sm, "node-1", true, 0, 85)
			},
			query:    "node-1",
			wantFull: true,
		},
		{
			name: "no reported slot total with a free slot",
			setup: func(sm *state.StreamStateManager) {
				sm.TouchNode("node-1", true)
				setNodeProcessing(sm, "node-1", true, 0, 0)
			},
			query:      "node-1",
			wantUsable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(context.Background(), "node-1", "", "", "origin-cluster", nil)
			tt.setup(sm)
			if usable, full := recordingOriginProcessing(tt.query, "origin-cluster"); usable != tt.wantUsable || full != tt.wantFull {
				t.Errorf("recordingOriginProcessing(%q) = usable %v full %v, want usable %v full %v", tt.query, usable, full, tt.wantUsable, tt.wantFull)
			}
		})
	}
}

// setNodeProcessing sets the processing capability + transcode slot fields the
// eligibility check reads. The metrics struct is anonymous, so the literal is
// repeated here verbatim.
func pushNodeMetrics(sm *state.StreamStateManager, nodeID string, capProcessing bool, classes map[string]state.ClassCapacity) {
	sm.UpdateNodeMetrics(nodeID, struct {
		CPU                  float64
		RAMMax               float64
		RAMCurrent           float64
		UpSpeed              float64
		DownSpeed            float64
		BWLimit              float64
		CapIngest            bool
		CapEdge              bool
		CapStorage           bool
		CapProcessing        bool
		Roles                []string
		StorageCapacityBytes uint64
		StorageUsedBytes     uint64
		ProcessingClasses    map[string]state.ClassCapacity
	}{
		CapProcessing:     capProcessing,
		ProcessingClasses: classes,
	})
}

func setNodeProcessing(sm *state.StreamStateManager, nodeID string, capProcessing bool, maxTranscodes, currentTranscodes int) {
	// A processing-capable node advertises a video_transcode class with the given
	// ceiling (0 = none reported) and in-flight count; a non-capable node advertises
	// no class at all.
	var classes map[string]state.ClassCapacity
	if capProcessing {
		classes = map[string]state.ClassCapacity{
			mist.ProcessingClassVideoTranscode: {Total: maxTranscodes, Used: currentTranscodes},
		}
	}
	pushNodeMetrics(sm, nodeID, capProcessing, classes)
}

// setNodeClassCapacity advertises an arbitrary set of processing classes on a
// processing-capable node (used to exercise class-aware routing).
func setNodeClassCapacity(sm *state.StreamStateManager, nodeID string, classes map[string]state.ClassCapacity) {
	pushNodeMetrics(sm, nodeID, true, classes)
}
