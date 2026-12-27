package handlers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	sidecarcfg "frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// --- convertStreamAPIToMistTrigger ---

func TestInternalMistRuntimeStreamDetection(t *testing.T) {
	if !isInternalMistRuntimeStream("processing+artifact") {
		t.Fatal("expected processing+ runtime to be internal")
	}
	for _, streamName := range []string{"live+stream", "pull+stream", "vod+asset", "dvr+asset", "bare-stream"} {
		if isInternalMistRuntimeStream(streamName) {
			t.Fatalf("expected %s to be external", streamName)
		}
	}
}

// --- vanish diff / offline lifecycle ---

func TestDiffVanishedStreams(t *testing.T) {
	set := func(names ...string) map[string]struct{} {
		m := make(map[string]struct{}, len(names))
		for _, n := range names {
			m[n] = struct{}{}
		}
		return m
	}

	vanished := diffVanishedStreams(set("a", "b", "c"), set("b"))
	if len(vanished) != 2 || vanished[0] != "a" || vanished[1] != "c" {
		t.Fatalf("expected sorted [a c], got %v", vanished)
	}
	if got := diffVanishedStreams(set("a"), set("a")); len(got) != 0 {
		t.Fatalf("expected no vanish for unchanged set, got %v", got)
	}
	if got := diffVanishedStreams(set(), set("a")); len(got) != 0 {
		t.Fatalf("expected no vanish for new streams, got %v", got)
	}
	if got := diffVanishedStreams(set("a", "b"), set()); len(got) != 2 {
		t.Fatalf("expected full vanish for emptied set, got %v", got)
	}
}

// TestOfflineReportableInternalName locks the vanish-diff population to
// source streams (live+/pull+) only. Artifact surfaces vanish whenever
// their viewers leave, and bare names are not self-describing (mist-native
// stream vs unprefixed artifact key vs leaked playback_id) — a colliding
// bare token could flip a real stream offline, so neither may produce
// offline stream-state writes from this path.
func TestOfflineReportableInternalName(t *testing.T) {
	cases := []struct {
		streamName string
		want       string
		ok         bool
	}{
		{"live+demo", "demo", true},
		{"pull+relayed", "relayed", true},
		{"bare-stream", "", false},
		{"vod+aabbccddeeff0011", "", false},
		{"dvr+recording-hash", "", false},
		{"processing+artifact", "", false},
	}
	for _, tc := range cases {
		got, ok := offlineReportableInternalName(tc.streamName)
		if got != tc.want || ok != tc.ok {
			t.Errorf("offlineReportableInternalName(%q) = (%q, %v), want (%q, %v)", tc.streamName, got, ok, tc.want, tc.ok)
		}
	}
}

// TestActiveStreamsFromResponse locks the authority classification of the
// active_streams member. Mist's fillActive leaves it JSON null when zero
// streams are active — that is an authoritative empty set (the last
// stream's vanish must still be reported) — while a missing key or a
// wrong-typed value must not be trusted: treating it as empty would
// synthesize offline events and feed lease reconciliation false absences.
func TestActiveStreamsFromResponse(t *testing.T) {
	streams, ok := activeStreamsFromResponse(map[string]any{
		"active_streams": map[string]any{"live+demo": map[string]any{}},
	})
	if !ok || len(streams) != 1 {
		t.Fatalf("map payload = (%v, %v), want authoritative with one stream", streams, ok)
	}

	streams, ok = activeStreamsFromResponse(map[string]any{"active_streams": nil})
	if !ok || len(streams) != 0 {
		t.Fatalf("null payload = (%v, %v), want authoritative empty", streams, ok)
	}

	if _, ok := activeStreamsFromResponse(map[string]any{}); ok {
		t.Fatal("missing key must not be authoritative")
	}
	if _, ok := activeStreamsFromResponse(map[string]any{"active_streams": "garbage"}); ok {
		t.Fatal("wrong-typed payload must not be authoritative")
	}
}

// TestUpdatePendingOffline pins the retry contract of the vanish diff:
// unseeded polls only record, a name is reported once it stayed missing for
// vanishConfirmation, vanished names persist across polls until a
// send succeeds (the caller deletes on success), and a stream that comes
// back is dropped from pending instead of being reported stale-offline.
func TestUpdatePendingOffline(t *testing.T) {
	set := func(names ...string) map[string]struct{} {
		m := make(map[string]struct{}, len(names))
		for _, n := range names {
			m[n] = struct{}{}
		}
		return m
	}

	// First successful poll: seeded=false must not merge anything.
	now := time.Now()
	pending := map[string]time.Time{}
	if got := updatePendingOffline(pending, nil, set("a", "b"), false, now); len(got) != 0 {
		t.Fatalf("unseeded poll must not report, got %v", got)
	}

	// "a" vanishes → reported once its absence is confirmed.
	if got := updatePendingOffline(pending, set("a", "b"), set("b"), true, now); len(got) != 0 {
		t.Fatalf("a first absence must not report, got %v", got)
	}
	now = now.Add(vanishConfirmation)
	if got := updatePendingOffline(pending, set("b"), set("b"), true, now); len(got) != 1 || got[0] != "a" {
		t.Fatalf("expected [a] reported, got %v", got)
	}

	// Send failed (caller did not delete): next poll retries "a" and picks
	// up the newly vanished "b".
	if got := updatePendingOffline(pending, set("b"), set(), true, now); len(got) != 1 || got[0] != "a" {
		t.Fatalf("expected only the confirmed a retried, got %v", got)
	}
	now = now.Add(vanishConfirmation)
	if got := updatePendingOffline(pending, set(), set(), true, now); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("expected retry [a b], got %v", got)
	}

	// "a" reappears before delivery: it drops out; "b" stays pending.
	if got := updatePendingOffline(pending, set(), set("a"), true, now); len(got) != 1 || got[0] != "b" {
		t.Fatalf("expected reappeared a dropped, [b] kept, got %v", got)
	}

	// Successful send deletes (caller behavior), leaving pending empty.
	delete(pending, "b")
	if got := updatePendingOffline(pending, set("a"), set("a"), true, now); len(got) != 0 {
		t.Fatalf("expected nothing pending, got %v", got)
	}
}

func TestBuildOfflineLifecycleTrigger(t *testing.T) {
	trigger := buildOfflineLifecycleTrigger("node-1", "demo")
	if trigger.GetTriggerUnixMillis() <= 0 || trigger.GetTriggerUnixMillis()/1000 != trigger.GetTimestamp() {
		t.Fatalf("offline observation lost its event-time fence: millis=%d seconds=%d", trigger.GetTriggerUnixMillis(), trigger.GetTimestamp())
	}

	if trigger.TriggerType != "STREAM_LIFECYCLE_UPDATE" {
		t.Fatalf("expected STREAM_LIFECYCLE_UPDATE, got %s", trigger.TriggerType)
	}
	if trigger.NodeId != "node-1" {
		t.Fatalf("expected node-1, got %s", trigger.NodeId)
	}
	if trigger.Blocking {
		t.Fatal("ordinary vanish lifecycle update must remain non-blocking")
	}

	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if slu.NodeId != "node-1" {
		t.Fatalf("expected payload node-1, got %s", slu.NodeId)
	}
	if slu.InternalName != "demo" {
		t.Fatalf("expected internal name demo, got %q", slu.InternalName)
	}
	if slu.Status != "offline" {
		t.Fatalf("expected status offline, got %q", slu.Status)
	}
	if slu.GetBufferState() != "EMPTY" {
		t.Fatalf("expected EMPTY buffer state, got %q", slu.GetBufferState())
	}
	if slu.TotalInputs == nil || *slu.TotalInputs != 0 {
		t.Fatalf("expected explicit zero inputs, got %v", slu.TotalInputs)
	}
	if slu.TotalViewers == nil || *slu.TotalViewers != 0 {
		t.Fatalf("expected explicit zero viewers, got %v", slu.TotalViewers)
	}
	// stream_id / tenant_id stay unset: Foghorn's applyStreamContext owns
	// that enrichment, and a poller-supplied guess could mis-attribute.
	if slu.StreamId != nil || slu.TenantId != nil {
		t.Fatalf("expected stream_id/tenant_id unset, got %v/%v", slu.StreamId, slu.TenantId)
	}
}

func TestBuildAcknowledgedOfflineLifecycleTrigger(t *testing.T) {
	observedAt := time.UnixMilli(1_700_000_000_123)
	trigger := buildAcknowledgedOfflineLifecycleTriggerAt("node-1", "demo", "generation-1", 42, observedAt)
	if !trigger.GetBlocking() {
		t.Fatal("admitted-runtime recovery must wait for Foghorn acknowledgement")
	}
	if trigger.GetRequestId() == "" || trigger.GetTriggerUuid() != trigger.GetRequestId() {
		t.Fatalf("expected one stable request identity, got request=%q trigger=%q", trigger.GetRequestId(), trigger.GetTriggerUuid())
	}
	if trigger.GetTriggerUnixMillis() != observedAt.UnixMilli() {
		t.Fatalf("event fence = %d, want %d", trigger.GetTriggerUnixMillis(), observedAt.UnixMilli())
	}
	if trigger.GetTriggerType() != "INGEST_RUNTIME_ABSENT" || trigger.GetIngestRuntimeAbsent().GetIngestGeneration() != "generation-1" || trigger.GetIngestRuntimeAbsent().GetIngestConnectorPid() != 42 {
		t.Fatalf("runtime absence payload = %+v", trigger.GetIngestRuntimeAbsent())
	}
}

func TestReconcileAdmittedRuntimePresenceRequiresDwellAndTombstonesExactGeneration(t *testing.T) {
	oldLogger := monitorLogger
	monitorLogger = logging.NewLogger()
	t.Cleanup(func() { monitorLogger = oldLogger })
	now := time.Now()
	record := control.AdmittedIngestGeneration{
		RuntimeName:  "live+demo",
		Generation:   "generation-1",
		ConnectorPID: 42,
		UpdatedAt:    now.Add(-time.Minute),
	}
	var sent int
	var marked []control.AdmittedIngestGeneration
	pm := &PrometheusMonitor{
		admittedRuntimeMissing: make(map[admittedRuntimeIdentity]time.Time),
		loadAdmittedGenerations: func() ([]control.AdmittedIngestGeneration, error) {
			return []control.AdmittedIngestGeneration{record}, nil
		},
		sendControlTrigger: func(trigger *ipcpb.MistTrigger, _ logging.Logger) (*control.MistTriggerResult, error) {
			sent++
			if !trigger.GetBlocking() || trigger.GetIngestRuntimeAbsent().GetLifecycle().GetStatus() != "offline" {
				t.Fatalf("unexpected reconciliation trigger: %+v", trigger)
			}
			return &control.MistTriggerResult{}, nil
		},
		markGenerationEnded: func(runtimeName, generation string, connectorPID int64) error {
			marked = append(marked, control.AdmittedIngestGeneration{
				RuntimeName: runtimeName, Generation: generation, ConnectorPID: connectorPID,
			})
			return nil
		},
	}

	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now)
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now.Add(admittedRuntimeMissingDwell-time.Millisecond))
	if sent != 0 {
		t.Fatalf("sent before dwell threshold: %d", sent)
	}
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now.Add(admittedRuntimeMissingDwell))
	if sent != 1 || len(marked) != 1 || marked[0].RuntimeName != record.RuntimeName || marked[0].Generation != record.Generation || marked[0].ConnectorPID != record.ConnectorPID {
		t.Fatalf("sent=%d marked=%+v, want exact admitted identity %+v", sent, marked, record)
	}
}

func TestReconcileAdmittedRuntimePresenceStartsDwellAfterAdmissionGrace(t *testing.T) {
	oldLogger := monitorLogger
	monitorLogger = logging.NewLogger()
	t.Cleanup(func() { monitorLogger = oldLogger })
	admittedAt := time.Now()
	record := control.AdmittedIngestGeneration{
		RuntimeName: "live+slow-source", Generation: "generation-slow", ConnectorPID: 73, UpdatedAt: admittedAt,
	}
	var sent int
	pm := &PrometheusMonitor{
		admittedRuntimeMissing: make(map[admittedRuntimeIdentity]time.Time),
		loadAdmittedGenerations: func() ([]control.AdmittedIngestGeneration, error) {
			return []control.AdmittedIngestGeneration{record}, nil
		},
		sendControlTrigger: func(*ipcpb.MistTrigger, logging.Logger) (*control.MistTriggerResult, error) {
			sent++
			return &control.MistTriggerResult{}, nil
		},
		markGenerationEnded: func(string, string, int64) error { return nil },
	}
	present := map[string]struct{}{record.RuntimeName: {}}
	emptySourceSet := map[string]map[int64]struct{}{record.RuntimeName: {}}

	for _, elapsed := range []time.Duration{10 * time.Second, 20 * time.Second} {
		pm.reconcileAdmittedRuntimePresence("node-1", present, emptySourceSet, admittedAt.Add(elapsed))
	}
	identity := admittedRuntimeIdentity{runtimeName: record.RuntimeName, generation: record.Generation, connectorPID: record.ConnectorPID}
	if got := pm.admittedRuntimeMissing[identity]; !got.IsZero() || sent != 0 {
		t.Fatalf("pre-grace observation: missing_since=%v sent=%d, want zero", got, sent)
	}

	pm.reconcileAdmittedRuntimePresence("node-1", present, emptySourceSet, admittedAt.Add(30*time.Second))
	pm.reconcileAdmittedRuntimePresence("node-1", present, emptySourceSet, admittedAt.Add(40*time.Second))
	if got := pm.admittedRuntimeMissing[identity]; !got.Equal(admittedAt.Add(30*time.Second)) || sent != 0 {
		t.Fatalf("post-grace dwell before threshold: missing_since=%v sent=%d", got, sent)
	}
	pm.reconcileAdmittedRuntimePresence("node-1", present, emptySourceSet, admittedAt.Add(50*time.Second))
	if sent != 1 {
		t.Fatalf("third post-grace authoritative miss sent=%d, want 1", sent)
	}
}

func TestReconcileAdmittedRuntimePresencePresentAndReplacementResetDwell(t *testing.T) {
	oldLogger := monitorLogger
	monitorLogger = logging.NewLogger()
	t.Cleanup(func() { monitorLogger = oldLogger })
	now := time.Now()
	record := control.AdmittedIngestGeneration{
		RuntimeName: "live+demo", Generation: "generation-1", ConnectorPID: 42, UpdatedAt: now.Add(-time.Minute),
	}
	var sent int
	pm := &PrometheusMonitor{
		admittedRuntimeMissing: make(map[admittedRuntimeIdentity]time.Time),
		loadAdmittedGenerations: func() ([]control.AdmittedIngestGeneration, error) {
			return []control.AdmittedIngestGeneration{record}, nil
		},
		sendControlTrigger: func(*ipcpb.MistTrigger, logging.Logger) (*control.MistTriggerResult, error) {
			sent++
			return &control.MistTriggerResult{}, nil
		},
		markGenerationEnded: func(string, string, int64) error { return nil },
	}

	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now)
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{record.RuntimeName: {}}, map[string]map[int64]struct{}{record.RuntimeName: {record.ConnectorPID: {}}}, now.Add(time.Second))
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now.Add(2*time.Second))
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now.Add(2*time.Second+admittedRuntimeMissingDwell-time.Millisecond))
	if sent != 0 {
		t.Fatalf("presence did not reset absence dwell: sent=%d", sent)
	}

	record.Generation = "generation-2"
	replacementMissing := now.Add(3 * time.Second)
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, replacementMissing)
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, replacementMissing.Add(admittedRuntimeMissingDwell-time.Millisecond))
	if sent != 0 {
		t.Fatalf("replacement generation inherited stale dwell: sent=%d", sent)
	}
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, replacementMissing.Add(admittedRuntimeMissingDwell))
	if sent != 1 {
		t.Fatalf("replacement generation was not sent after its own dwell: sent=%d", sent)
	}
}

func TestReconcileAdmittedRuntimePresenceRequiresExactSourcePID(t *testing.T) {
	oldLogger := monitorLogger
	monitorLogger = logging.NewLogger()
	t.Cleanup(func() { monitorLogger = oldLogger })
	now := time.Now()
	record := control.AdmittedIngestGeneration{
		RuntimeName: "live+reused", Generation: "generation-old", ConnectorPID: 42, UpdatedAt: now.Add(-time.Minute),
	}
	var sent int
	pm := &PrometheusMonitor{
		admittedRuntimeMissing: make(map[admittedRuntimeIdentity]time.Time),
		loadAdmittedGenerations: func() ([]control.AdmittedIngestGeneration, error) {
			return []control.AdmittedIngestGeneration{record}, nil
		},
		sendControlTrigger: func(*ipcpb.MistTrigger, logging.Logger) (*control.MistTriggerResult, error) {
			sent++
			return &control.MistTriggerResult{}, nil
		},
		markGenerationEnded: func(string, string, int64) error { return nil },
	}
	present := map[string]struct{}{record.RuntimeName: {}}
	replacement := map[string]map[int64]struct{}{record.RuntimeName: {99: {}}}
	pm.reconcileAdmittedRuntimePresence("node-1", present, replacement, now)
	pm.reconcileAdmittedRuntimePresence("node-1", present, replacement, now.Add(admittedRuntimeMissingDwell))
	if sent != 1 {
		t.Fatalf("same runtime name with a replacement source pid sent=%d, want 1 offline reconciliation", sent)
	}
}

func TestSourcePIDsFromStreamDataRequiresIntegralArray(t *testing.T) {
	empty, ok := sourcePIDsFromStreamData(map[string]any{"sourcepids": []any{}})
	if !ok || len(empty) != 0 {
		t.Fatalf("explicit empty sourcepids = %v, authoritative=%v; want authoritative empty set", empty, ok)
	}
	pids, ok := sourcePIDsFromStreamData(map[string]any{"sourcepids": []any{float64(42), float64(99)}})
	if !ok {
		t.Fatal("valid sourcepids array was rejected")
	}
	if _, found := pids[42]; !found {
		t.Fatalf("parsed pids = %v, want 42", pids)
	}
	for _, value := range []any{nil, "42", []any{"42"}, []any{float64(4.2)}} {
		if _, ok := sourcePIDsFromStreamData(map[string]any{"sourcepids": value}); ok {
			t.Fatalf("malformed sourcepids %#v was accepted", value)
		}
	}
}

func TestReconcileAdmittedRuntimePresenceRetriesAbortedAcknowledgement(t *testing.T) {
	oldLogger := monitorLogger
	monitorLogger = logging.NewLogger()
	t.Cleanup(func() { monitorLogger = oldLogger })
	now := time.Now()
	record := control.AdmittedIngestGeneration{
		RuntimeName: "live+retry", Generation: "generation-retry", ConnectorPID: 51, UpdatedAt: now.Add(-time.Minute),
	}
	var sent, marked int
	pm := &PrometheusMonitor{
		admittedRuntimeMissing: make(map[admittedRuntimeIdentity]time.Time),
		loadAdmittedGenerations: func() ([]control.AdmittedIngestGeneration, error) {
			return []control.AdmittedIngestGeneration{record}, nil
		},
		sendControlTrigger: func(*ipcpb.MistTrigger, logging.Logger) (*control.MistTriggerResult, error) {
			sent++
			return &control.MistTriggerResult{Abort: sent == 1}, nil
		},
		markGenerationEnded: func(string, string, int64) error {
			marked++
			return nil
		},
	}

	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now)
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now.Add(admittedRuntimeMissingDwell))
	if sent != 1 || marked != 0 {
		t.Fatalf("aborted acknowledgement must stay pending: sent=%d marked=%d", sent, marked)
	}
	pm.reconcileAdmittedRuntimePresence("node-1", map[string]struct{}{}, nil, now.Add(admittedRuntimeMissingDwell+time.Second))
	if sent != 2 || marked != 1 {
		t.Fatalf("next poll must retry and tombstone after success: sent=%d marked=%d", sent, marked)
	}
}

func TestConvertStreamAPI_FullPayload(t *testing.T) {
	streamData := map[string]interface{}{
		"viewers":     float64(42),
		"inputs":      float64(1),
		"upbytes":     float64(1024000),
		"downbytes":   float64(8192000),
		"replicated":  true,
		"packsent":    float64(10000),
		"packloss":    float64(5),
		"packretrans": float64(3),
		"viewseconds": float64(12345),
	}
	healthData := map[string]interface{}{
		"buffer":      float64(500),
		"jitter":      float64(10),
		"maxkeepaway": float64(2000),
		"issues":      "HLSnoaudio!",
	}
	trackDetails := []map[string]interface{}{
		{
			"type":         "video",
			"width":        1920,
			"height":       1080,
			"fps":          float64(30),
			"bitrate_kbps": 6000,
			"codec":        "H264",
			"buffer":       200,
			"jitter":       5,
		},
		{
			"type":         "audio",
			"channels":     2,
			"sample_rate":  48000,
			"codec":        "AAC",
			"bitrate_kbps": 128,
		},
	}

	trigger := convertStreamAPIToMistTrigger("node-1", "live+test", "test", streamData, healthData, trackDetails, 2, logging.NewLogger())

	if trigger.TriggerType != "STREAM_LIFECYCLE_UPDATE" {
		t.Fatalf("expected STREAM_LIFECYCLE_UPDATE, got %s", trigger.TriggerType)
	}
	if trigger.NodeId != "node-1" {
		t.Fatalf("expected node-1, got %s", trigger.NodeId)
	}

	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if slu.InternalName != "test" {
		t.Fatalf("expected internal name 'test', got %q", slu.InternalName)
	}
	if slu.Status != "live" {
		t.Fatalf("expected status 'live', got %q", slu.Status)
	}
	if slu.GetTotalViewers() != 42 {
		t.Fatalf("expected 42 viewers, got %d", slu.GetTotalViewers())
	}
	if slu.GetTotalInputs() != 1 {
		t.Fatalf("expected 1 input, got %d", slu.GetTotalInputs())
	}
	if slu.GetUploadedBytes() != 1024000 {
		t.Fatalf("expected 1024000 uploaded bytes, got %d", slu.GetUploadedBytes())
	}
	if slu.GetDownloadedBytes() != 8192000 {
		t.Fatalf("expected 8192000 downloaded bytes, got %d", slu.GetDownloadedBytes())
	}
	if !slu.GetReplicated() {
		t.Fatal("expected replicated=true")
	}
	if slu.GetPacketsSent() != 10000 {
		t.Fatalf("expected 10000 packets sent, got %d", slu.GetPacketsSent())
	}
	if slu.GetPacketsLost() != 5 {
		t.Fatalf("expected 5 packets lost, got %d", slu.GetPacketsLost())
	}
	if slu.GetPacketsRetransmitted() != 3 {
		t.Fatalf("expected 3 retransmitted, got %d", slu.GetPacketsRetransmitted())
	}
	if slu.GetViewerSeconds() != 12345 {
		t.Fatalf("expected 12345 viewer seconds, got %d", slu.GetViewerSeconds())
	}
	if slu.GetBufferMs() != 500 {
		t.Fatalf("expected 500 buffer ms, got %d", slu.GetBufferMs())
	}
	if slu.GetJitterMs() != 10 {
		t.Fatalf("expected 10 jitter ms, got %d", slu.GetJitterMs())
	}
	if slu.GetMaxKeepawayMs() != 2000 {
		t.Fatalf("expected 2000 max keepaway, got %d", slu.GetMaxKeepawayMs())
	}
	if !slu.GetHasIssues() {
		t.Fatal("expected has_issues=true")
	}

	// Quality tier should be "1080p30 H264 @ 6.0Mbps"
	qt := slu.GetQualityTier()
	if qt != "1080p30 H264 @ 6.0Mbps" {
		t.Fatalf("expected quality tier '1080p30 H264 @ 6.0Mbps', got %q", qt)
	}
	if slu.GetPrimaryWidth() != 1920 {
		t.Fatalf("expected primary width 1920, got %d", slu.GetPrimaryWidth())
	}
	if slu.GetPrimaryHeight() != 1080 {
		t.Fatalf("expected primary height 1080, got %d", slu.GetPrimaryHeight())
	}
	if slu.GetAudioChannels() != 2 {
		t.Fatalf("expected 2 audio channels, got %d", slu.GetAudioChannels())
	}
	if slu.GetAudioSampleRate() != 48000 {
		t.Fatalf("expected 48000 sample rate, got %d", slu.GetAudioSampleRate())
	}
	if slu.GetTrackCount() != 2 {
		t.Fatalf("expected track count 2, got %d", slu.GetTrackCount())
	}
}

func TestConvertStreamAPI_ReplicatedFromMistTags(t *testing.T) {
	streamData := map[string]interface{}{
		"inputs": float64(1),
		"tags":   []interface{}{"replicated"},
	}

	trigger := convertStreamAPIToMistTrigger("node-1", "live+test", "test", streamData, nil, nil, 0, logging.NewLogger())

	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if !slu.GetReplicated() {
		t.Fatal("expected replicated=true from Mist active_streams tags")
	}
}

func TestConvertStreamAPI_ReplicatedFromMistRep(t *testing.T) {
	streamData := map[string]interface{}{
		"inputs": float64(1),
		"rep":    true,
	}

	trigger := convertStreamAPIToMistTrigger("node-1", "live+test", "test", streamData, nil, nil, 0, logging.NewLogger())

	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if !slu.GetReplicated() {
		t.Fatal("expected replicated=true from Mist rep flag")
	}
}

func TestConvertStreamAPI_MinimalPayload(t *testing.T) {
	trigger := convertStreamAPIToMistTrigger("node-1", "live+test", "test", nil, nil, nil, 0, logging.NewLogger())

	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if slu.Status != "waiting" {
		t.Fatalf("expected status 'waiting', got %q", slu.Status)
	}
	if slu.TotalViewers != nil {
		t.Fatalf("expected nil viewers, got %d", slu.GetTotalViewers())
	}
	if slu.QualityTier != nil {
		t.Fatalf("expected nil quality tier, got %q", slu.GetQualityTier())
	}
	if slu.GetHasIssues() {
		t.Fatal("expected no issues for nil data")
	}
}

func TestConvertStreamAPI_ZeroInputPlaceholderIsNotLive(t *testing.T) {
	streamData := map[string]interface{}{
		"viewers": float64(0),
		"inputs":  float64(0),
	}

	trigger := convertStreamAPIToMistTrigger("node-1", "live+pull", "pull", streamData, nil, nil, 0, logging.NewLogger())
	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if slu.Status != "waiting" {
		t.Fatalf("expected waiting status for zero-input placeholder, got %q", slu.Status)
	}
}

func TestConvertStreamAPI_ZeroInputsWithStaleTracksIsNotLive(t *testing.T) {
	streamData := map[string]interface{}{
		"viewers": float64(1),
		"inputs":  float64(0),
	}
	tracks := []map[string]interface{}{
		{"type": "video", "height": 480, "codec": "H264"},
	}

	trigger := convertStreamAPIToMistTrigger("node-1", "live+demo", "demo", streamData, nil, tracks, 1, logging.NewLogger())
	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil {
		t.Fatal("expected StreamLifecycleUpdate payload")
	}
	if slu.Status != "waiting" {
		t.Fatalf("expected waiting status when Mist reports zero inputs, got %q", slu.Status)
	}
}

func TestConvertStreamAPI_TrackDetails(t *testing.T) {
	streamData := map[string]interface{}{
		"packsent": float64(1000),
		"packloss": float64(100), // 10% loss — should trigger "High packet loss"
	}
	trackDetails := []map[string]interface{}{
		{
			"type":   "video",
			"height": 720,
			"fps":    float64(60),
			"codec":  "VP9",
			"jitter": 150, // High jitter
			"buffer": 30,  // Low buffer
		},
		{
			"type":   "video",
			"height": 480,
			"fps":    float64(30),
		},
		{
			"type":        "audio",
			"channels":    6,
			"sample_rate": 44100,
			"codec":       "OPUS",
		},
	}

	trigger := convertStreamAPIToMistTrigger("node-2", "live+multi", "multi", streamData, nil, trackDetails, 3, logging.NewLogger())
	slu := trigger.GetStreamLifecycleUpdate()

	// Should pick first video track (720p60)
	if slu.GetQualityTier() != "720p60 VP9" {
		t.Fatalf("expected '720p60 VP9', got %q", slu.GetQualityTier())
	}
	// First audio track
	if slu.GetAudioChannels() != 6 {
		t.Fatalf("expected 6 channels, got %d", slu.GetAudioChannels())
	}
	// Issues: high packet loss + high jitter + low buffer
	if !slu.GetHasIssues() {
		t.Fatal("expected issues from packet loss + jitter + buffer")
	}
	desc := slu.GetIssuesDescription()
	if desc == "" {
		t.Fatal("expected non-empty issues description")
	}
}

func TestConvertStreamAPI_ResolutionTiers(t *testing.T) {
	tests := []struct {
		height int
		fps    float64
		want   string
	}{
		{2160, 60, "2160p60"},
		{1440, 30, "1440p30"},
		{1080, 0, "1080p"},
		{720, 24, "720p24"},
		{480, 30, "480p30"},
		{360, 0, "SD"},
	}

	for _, tt := range tests {
		streamData := map[string]interface{}{}
		tracks := []map[string]interface{}{
			{"type": "video", "height": tt.height, "fps": tt.fps},
		}
		trigger := convertStreamAPIToMistTrigger("n", "s", "s", streamData, nil, tracks, 1, logging.NewLogger())
		got := trigger.GetStreamLifecycleUpdate().GetQualityTier()
		if got != tt.want {
			t.Errorf("height=%d fps=%v: expected %q, got %q", tt.height, tt.fps, tt.want, got)
		}
	}
}

// --- convertClientAPIToMistTrigger ---

// A viewer session is reported under the stream's internal name. A stream that
// runs under a runtime name carries a suffix that is not part of that name.
func TestConvertClientAPI_RuntimeNameReportsTheInternalName(t *testing.T) {
	for stream, want := range map[string]string{
		"live+stream": "stream",
		"live+stream_fw1p_84ed1d3113d2468db7b5ef132d4e3ee9": "stream",
		"live+stream_fw1r_84ed1d3113d2468db7b5ef132d4e3ee9": "stream",
		"vod+artifact": "artifact",
		"plain":        "plain",
	} {
		trigger := convertClientAPIToMistTrigger("node-1", stream, "HLS", "1.2.3.4", "sess", 0, 0, 0, 0, 0, 0, 0, 0, 0, logging.NewLogger())
		if got := trigger.GetClientLifecycleUpdate().GetInternalName(); got != want {
			t.Errorf("stream %q reported as %q, want %q", stream, got, want)
		}
	}
}

func TestConvertClientAPI_FullPayload(t *testing.T) {
	trigger := convertClientAPIToMistTrigger(
		"node-1", "live+stream",
		"HLS", "1.2.3.4", "session-abc",
		120.5, 45.2,
		512000, 2048000,
		100000, 50000, 9500, 50, 10,
		logging.NewLogger(),
	)

	if trigger.TriggerType != "CLIENT_LIFECYCLE_UPDATE" {
		t.Fatalf("expected CLIENT_LIFECYCLE_UPDATE, got %s", trigger.TriggerType)
	}

	clu := trigger.GetClientLifecycleUpdate()
	if clu == nil {
		t.Fatal("expected ClientLifecycleUpdate payload")
	}
	if clu.NodeId != "node-1" {
		t.Fatalf("expected node-1, got %s", clu.NodeId)
	}
	if clu.InternalName != "stream" {
		t.Fatalf("expected internal name 'stream', got %q", clu.InternalName)
	}
	if clu.Protocol != "HLS" {
		t.Fatalf("expected protocol HLS, got %s", clu.Protocol)
	}
	if clu.Host != "1.2.3.4" {
		t.Fatalf("expected host 1.2.3.4, got %s", clu.Host)
	}
	if clu.GetSessionId() != "session-abc" {
		t.Fatalf("expected session ID, got %q", clu.GetSessionId())
	}
	if clu.GetConnectionTime() != float32(120.5) {
		t.Fatalf("expected connection time 120.5, got %v", clu.GetConnectionTime())
	}
	if clu.GetPosition() != float32(45.2) {
		t.Fatalf("expected position 45.2, got %v", clu.GetPosition())
	}
	if clu.GetBandwidthInBps() != 512000 {
		t.Fatalf("expected bandwidth in 512000, got %d", clu.GetBandwidthInBps())
	}
	if clu.GetBandwidthOutBps() != 2048000 {
		t.Fatalf("expected bandwidth out 2048000, got %d", clu.GetBandwidthOutBps())
	}
	if clu.GetBytesDownloaded() != 100000 {
		t.Fatalf("expected 100000 bytes down, got %d", clu.GetBytesDownloaded())
	}
	if clu.GetBytesUploaded() != 50000 {
		t.Fatalf("expected 50000 bytes up, got %d", clu.GetBytesUploaded())
	}
	if clu.GetPacketsSent() != 9500 {
		t.Fatalf("expected 9500 packets sent, got %d", clu.GetPacketsSent())
	}
	if clu.GetPacketsLost() != 50 {
		t.Fatalf("expected 50 packets lost, got %d", clu.GetPacketsLost())
	}
	if clu.GetPacketsRetransmitted() != 10 {
		t.Fatalf("expected 10 retransmitted, got %d", clu.GetPacketsRetransmitted())
	}
}

func TestConvertClientAPI_GeneratesUniqueEventID(t *testing.T) {
	// Each sample produced by Helmsman must carry a distinct event_id so
	// downstream replay-dedup audits (count() - uniqExact(event_id)) work.
	const n = 100
	seen := make(map[string]struct{}, n)
	for i := range n {
		trigger := convertClientAPIToMistTrigger(
			"node-1", "live+s", "HLS", "1.2.3.4", "sess",
			0, 0, 0, 0, 0, 0, 0, 0, 0,
			logging.NewLogger(),
		)
		clu := trigger.GetClientLifecycleUpdate()
		id := clu.GetEventId()
		if id == "" {
			t.Fatalf("sample %d: empty event_id; replay dedup needs a stable identifier per sample", i)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("sample %d: duplicate event_id %q from converter — every sample must be unique", i, id)
		}
		seen[id] = struct{}{}
	}
}

func TestConvertClientAPI_ZeroValues(t *testing.T) {
	trigger := convertClientAPIToMistTrigger(
		"node-1", "live+s",
		"RTMP", "0.0.0.0", "",
		0, 0,
		0, 0,
		0, 0, 0, 0, 0,
		logging.NewLogger(),
	)

	clu := trigger.GetClientLifecycleUpdate()
	if clu.Action != "connect" {
		t.Fatalf("expected action 'connect', got %q", clu.Action)
	}
	if clu.SessionId != nil {
		t.Fatalf("expected nil session ID for empty string, got %q", clu.GetSessionId())
	}
	if clu.GetBandwidthInBps() != 0 {
		t.Fatalf("expected 0 bandwidth, got %d", clu.GetBandwidthInBps())
	}
	if clu.GetPacketsSent() != 0 {
		t.Fatalf("expected 0 packets sent, got %d", clu.GetPacketsSent())
	}
}

// --- convertNodeAPIToMistTrigger ---

func TestConvertNodeAPIAbsentListenersWithdrawPreviousReport(t *testing.T) {
	pm := &PrometheusMonitor{edgePublicURL: "https://edge.example"}
	trigger := pm.convertNodeAPIToMistTrigger("node", map[string]any{"cpu": float64(1)}, logging.NewLogger())
	if got := trigger.GetNodeLifecycleUpdate().GetOutputsJson(); got != "{}" {
		t.Fatalf("successful empty listener report did not withdraw previous URLs: %q", got)
	}
}

// Mist v0.3.13 advertises TSSRT on its default port without the port.
func TestConvertNodeAPIReportsSRTListenerWithConfiguredPort(t *testing.T) {
	sidecarcfg.RecordMistListenerPorts(map[string]any{"config": map[string]any{"protocols": []any{
		map[string]any{"connector": "TSSRT", "port": float64(8889)},
	}}})
	t.Cleanup(func() { sidecarcfg.RecordMistListenerPorts(nil) })
	pm := &PrometheusMonitor{edgePublicURL: "https://edge.example"}
	jsonData := map[string]any{"outputs": map[string]any{
		"TSSRT": "srt://HOST/?streamid=$",
		"RTMP":  "rtmp://HOST/play/$",
	}}

	nlu := pm.convertNodeAPIToMistTrigger("node", jsonData, logging.NewLogger()).GetNodeLifecycleUpdate()
	var outputs map[string]any
	if err := json.Unmarshal([]byte(nlu.GetOutputsJson()), &outputs); err != nil {
		t.Fatal(err)
	}
	if outputs["TSSRT"] != "srt://HOST:8889/?streamid=$" {
		t.Fatalf("TSSRT listener = %v, want the configured port filled in", outputs["TSSRT"])
	}
	if outputs["RTMP"] != "rtmp://HOST/play/$" {
		t.Fatalf("RTMP listener changed: %v", outputs["RTMP"])
	}
	if !mist.SupportsIngestProtocol(outputs, "https://edge.example", "srt") {
		t.Fatal("reported SRT listener is not an ingest point for Foghorn")
	}
	if jsonData["outputs"].(map[string]any)["TSSRT"] != "srt://HOST/?streamid=$" {
		t.Fatal("the cached Mist snapshot was modified")
	}

	sidecarcfg.RecordMistListenerPorts(nil)
	nlu = pm.convertNodeAPIToMistTrigger("node", jsonData, logging.NewLogger()).GetNodeLifecycleUpdate()
	outputs = nil
	if err := json.Unmarshal([]byte(nlu.GetOutputsJson()), &outputs); err != nil {
		t.Fatal(err)
	}
	if mist.SupportsIngestProtocol(outputs, "https://edge.example", "srt") {
		t.Fatal("an SRT listener without a known port must not be offered for ingest")
	}
}

func TestConvertNodeAPI_FullPayload(t *testing.T) {
	pm := &PrometheusMonitor{
		edgePublicURL: "https://edge.example.com",
		baseURL:       "http://mist.internal:4242",
		lastBwUp:      1000,
		lastBwDown:    5000,
		lastPollTime:  time.Now().Add(-5 * time.Second),
	}

	jsonData := map[string]interface{}{
		"cpu":       float64(45),
		"mem_total": float64(8388608),
		"mem_used":  float64(4194304),
		"shm_total": float64(1048576),
		"shm_used":  float64(524288),
		"bw":        []interface{}{float64(2000), float64(10000)},
		"curr":      []interface{}{float64(10), float64(2), float64(5), float64(0), float64(3)},
		"bwlimit":   float64(134217728),
		"loc": map[string]interface{}{
			"lat":  float64(37.7749),
			"lon":  float64(-122.4194),
			"name": "San Francisco",
		},
		"triggers": map[string]interface{}{
			"PUSH_END": map[string]interface{}{"count": float64(5)},
		},
		"outputs": map[string]interface{}{
			"HLS": map[string]interface{}{"enabled": true},
		},
		"streams": map[string]interface{}{
			"live+demo_stream": map[string]interface{}{
				"curr": []interface{}{float64(5), float64(1)},
				"bw":   []interface{}{float64(100), float64(500)},
				"tags": []interface{}{"replicated"},
			},
		},
	}

	trigger := pm.convertNodeAPIToMistTrigger("node-1", jsonData, logging.NewLogger())

	if trigger.TriggerType != "NODE_LIFECYCLE_UPDATE" {
		t.Fatalf("expected NODE_LIFECYCLE_UPDATE, got %s", trigger.TriggerType)
	}

	nlu := trigger.GetNodeLifecycleUpdate()
	if nlu == nil {
		t.Fatal("expected NodeLifecycleUpdate payload")
	}
	if nlu.BaseUrl != "https://edge.example.com" {
		t.Fatalf("expected public edge URL, got %q", nlu.BaseUrl)
	}
	// Mist's cpu is per-mille: 45 means 4.5 %, i.e. 45 tenths.
	if nlu.CpuTenths != 45 {
		t.Fatalf("expected CPU tenths 45, got %d", nlu.CpuTenths)
	}
	if nlu.RamMax != 8589934592 {
		t.Fatalf("expected RAM max 8GB, got %d", nlu.RamMax)
	}
	if nlu.RamCurrent != 4294967296 {
		t.Fatalf("expected RAM current 4GB, got %d", nlu.RamCurrent)
	}
	if nlu.ShmTotalBytes != 1073741824 {
		t.Fatalf("expected SHM total 1GB, got %d", nlu.ShmTotalBytes)
	}
	if nlu.ShmUsedBytes != 536870912 {
		t.Fatalf("expected SHM used 512MB, got %d", nlu.ShmUsedBytes)
	}
	if nlu.ConnectionsCurrent != 10 {
		t.Fatalf("expected 10 current connections, got %d", nlu.ConnectionsCurrent)
	}
	if nlu.ConnectionsInputs != 2 {
		t.Fatalf("expected 2 inputs, got %d", nlu.ConnectionsInputs)
	}
	if nlu.ConnectionsOutgoing != 5 {
		t.Fatalf("expected 5 outgoing, got %d", nlu.ConnectionsOutgoing)
	}
	if nlu.ConnectionsCached != 3 {
		t.Fatalf("expected 3 cached, got %d", nlu.ConnectionsCached)
	}
	if nlu.BwLimit != 134217728 {
		t.Fatalf("expected bwlimit 128MB, got %d", nlu.BwLimit)
	}
	if nlu.Latitude != 37.7749 {
		t.Fatalf("expected latitude 37.7749, got %f", nlu.Latitude)
	}
	if nlu.Longitude != -122.4194 {
		t.Fatalf("expected longitude -122.4194, got %f", nlu.Longitude)
	}
	if nlu.Location != "San Francisco" {
		t.Fatalf("expected location 'San Francisco', got %q", nlu.Location)
	}
	if nlu.TriggersJson == "" {
		t.Fatal("expected triggers JSON to be populated")
	}
	if nlu.OutputsJson == "" {
		t.Fatal("expected outputs JSON to be populated")
	}
	if !nlu.IsHealthy {
		t.Fatal("expected node to be healthy (all metrics below 90%)")
	}
	// Bandwidth rate from delta
	if nlu.BandwidthOutTotal != 2000 {
		t.Fatalf("expected bw out total 2000, got %d", nlu.BandwidthOutTotal)
	}
	if nlu.BandwidthInTotal != 10000 {
		t.Fatalf("expected bw in total 10000, got %d", nlu.BandwidthInTotal)
	}
	if nlu.UpSpeed == 0 {
		t.Fatal("expected non-zero up speed from delta calculation")
	}
	// Streams map
	if len(nlu.Streams) != 1 {
		t.Fatalf("expected 1 stream, got %d", len(nlu.Streams))
	}
	if sd, ok := nlu.Streams["demo_stream"]; !ok {
		t.Fatal("expected stream key 'demo_stream' (normalized)")
	} else {
		if sd.Total != 5 {
			t.Fatalf("expected 5 viewers, got %d", sd.Total)
		}
		if sd.Inputs != 1 {
			t.Fatalf("expected 1 input, got %d", sd.Inputs)
		}
		if !sd.Replicated {
			t.Fatal("expected replicated=true from Mist tags")
		}
	}
	if nlu.ActiveStreams != 1 {
		t.Fatalf("expected 1 active stream, got %d", nlu.ActiveStreams)
	}
}

func TestConvertNodeAPI_MissingFields(t *testing.T) {
	appconfigtest.Setenv(t, "MIST_ONNX_PROFILE", "cuda")
	pm := &PrometheusMonitor{
		baseURL: "http://mist:4242",
	}

	// Minimal data — only CPU
	jsonData := map[string]interface{}{
		"cpu": float64(10),
	}

	trigger := pm.convertNodeAPIToMistTrigger("node-2", jsonData, logging.NewLogger())
	nlu := trigger.GetNodeLifecycleUpdate()

	if nlu.BaseUrl != "http://mist:4242" {
		t.Fatalf("expected fallback to baseURL, got %q", nlu.BaseUrl)
	}
	if nlu.CpuTenths != 10 {
		t.Fatalf("expected 10 cpu tenths, got %d", nlu.CpuTenths)
	}
	if nlu.RamMax != 0 {
		t.Fatalf("expected 0 RAM max, got %d", nlu.RamMax)
	}
	// A missing seed and missing Mist limit do not invent a node budget.
	if nlu.BwLimit != 0 {
		t.Fatalf("expected no reported budget without a seed or Mist limit, got %d", nlu.BwLimit)
	}
	if nlu.UpSpeed != 0 {
		t.Fatalf("expected 0 up speed on first poll, got %d", nlu.UpSpeed)
	}
	if nlu.OnnxProfile != "cuda" {
		t.Fatalf("expected reported ONNX profile cuda, got %q", nlu.OnnxProfile)
	}
}

func TestConvertNodeAPI_ProvisioningEnvDoesNotOverrideMist(t *testing.T) {
	appconfigtest.Setenv(t, "HELMSMAN_BW_LIMIT_BYTES_PER_SEC", "250000000")
	pm := &PrometheusMonitor{baseURL: "http://mist:4242"}
	jsonData := map[string]interface{}{
		"cpu":     float64(10),
		"bwlimit": float64(134217728),
	}

	trigger := pm.convertNodeAPIToMistTrigger("node-override", jsonData, logging.NewLogger())
	nlu := trigger.GetNodeLifecycleUpdate()

	if nlu.BwLimit != 134217728 {
		t.Fatalf("expected Mist budget without a capacity seed, got %d", nlu.BwLimit)
	}
}

func TestConvertNodeAPI_NilData(t *testing.T) {
	pm := &PrometheusMonitor{baseURL: "http://mist:4242"}
	trigger := pm.convertNodeAPIToMistTrigger("node-3", nil, logging.NewLogger())
	nlu := trigger.GetNodeLifecycleUpdate()

	if nlu.IsHealthy {
		t.Fatal("expected unhealthy when no mist data")
	}
	if nlu.CpuTenths != 0 {
		t.Fatalf("expected 0 CPU, got %d", nlu.CpuTenths)
	}
}

func TestConvertNodeAPI_LegacyBandwidthFormat(t *testing.T) {
	pm := &PrometheusMonitor{baseURL: "http://mist:4242"}
	jsonData := map[string]interface{}{
		"cpu": float64(10),
		"bandwidth": map[string]interface{}{
			"up":   float64(1000000),
			"down": float64(5000000),
		},
	}

	trigger := pm.convertNodeAPIToMistTrigger("node-4", jsonData, logging.NewLogger())
	nlu := trigger.GetNodeLifecycleUpdate()

	if nlu.UpSpeed != 1000000 {
		t.Fatalf("expected legacy up speed 1000000, got %d", nlu.UpSpeed)
	}
	if nlu.DownSpeed != 5000000 {
		t.Fatalf("expected legacy down speed 5000000, got %d", nlu.DownSpeed)
	}
}

func TestConvertNodeAPI_ObsoleteRAMObjectIgnored(t *testing.T) {
	pm := &PrometheusMonitor{baseURL: "http://mist:4242"}
	jsonData := map[string]interface{}{
		"cpu": float64(10),
		"ram": map[string]interface{}{
			"max":     float64(8000000000),
			"current": float64(4000000000),
		},
	}

	trigger := pm.convertNodeAPIToMistTrigger("node-5", jsonData, logging.NewLogger())
	nlu := trigger.GetNodeLifecycleUpdate()

	if nlu.RamMax != 0 {
		t.Fatalf("obsolete RAM object supplied max, got %d", nlu.RamMax)
	}
	if nlu.RamCurrent != 0 {
		t.Fatalf("obsolete RAM object supplied current, got %d", nlu.RamCurrent)
	}
}

// --- Utility functions ---

func TestEvaluateNodeHealth_Boundary(t *testing.T) {
	if !evaluateNodeHealth(true, 90, 90) {
		t.Fatal("expected healthy at exactly 90%")
	}
	if !evaluateNodeHealth(true, 90.1, 90) {
		t.Fatal("expected CPU pressure to be handled by scoring, not node health")
	}
}

func TestRolesFromCapabilityFlags(t *testing.T) {
	roles := rolesFromCapabilityFlags("1", "true", "0", "false")
	if len(roles) != 2 {
		t.Fatalf("expected 2 roles, got %d: %v", len(roles), roles)
	}
	if roles[0] != "ingest" || roles[1] != "edge" {
		t.Fatalf("expected [ingest, edge], got %v", roles)
	}

	// Defaults to true when empty
	allRoles := rolesFromCapabilityFlags("", "", "", "")
	if len(allRoles) != 4 {
		t.Fatalf("expected 4 roles for empty flags, got %d: %v", len(allRoles), allRoles)
	}
}

func TestInterpretCapabilityFlag(t *testing.T) {
	tests := []struct {
		value string
		def   bool
		want  bool
	}{
		{"", true, true},
		{"", false, false},
		{"1", false, true},
		{"true", false, true},
		{"yes", false, true},
		{"TRUE", false, true},
		{"0", true, false},
		{"no", true, false},
		{"false", true, false},
	}
	for _, tt := range tests {
		got := interpretCapabilityFlag(tt.value, tt.def)
		if got != tt.want {
			t.Errorf("interpretCapabilityFlag(%q, %v) = %v, want %v", tt.value, tt.def, got, tt.want)
		}
	}
}

// --- Scan functions ---

func setupScanLogger(t *testing.T) {
	t.Helper()
	old := monitorLogger
	monitorLogger = logging.NewLogger()
	t.Cleanup(func() { monitorLogger = old })
}

// Until a COMPLETE scan has populated the index, the reported snapshot must be flagged incomplete so
// Foghorn does not treat an empty/partial index as an authoritative "node holds nothing".
func TestCaptureArtifactSnapshot_IncompleteUntilTrusted(t *testing.T) {
	setupScanLogger(t)
	oldMonitor := prometheusMonitor
	prometheusMonitor = &PrometheusMonitor{artifactIndex: make(map[string]*ClipInfo)}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	if _, _, _, incomplete := captureArtifactSnapshot(); !incomplete {
		t.Fatal("expected incomplete=true before any complete scan")
	}

	// A complete scan marks the index trusted AND the current scan healthy.
	prometheusMonitor.mutex.Lock()
	prometheusMonitor.artifactIndexTrusted = true
	prometheusMonitor.artifactScanHealthy = true
	prometheusMonitor.mutex.Unlock()

	if _, _, reportedAtMs, incomplete := captureArtifactSnapshot(); incomplete {
		t.Fatal("expected incomplete=false once the index is trusted and the scan is healthy")
	} else if reportedAtMs <= 0 {
		t.Fatalf("snapshot capture time = %d, want node-clock milliseconds", reportedAtMs)
	}

	// A subsequent FAILED scan drops scan health (while the trusted last-good index is retained), which
	// MUST re-flag the report incomplete so Foghorn re-arms the artifact cordon for this node.
	prometheusMonitor.mutex.Lock()
	prometheusMonitor.artifactScanHealthy = false
	prometheusMonitor.mutex.Unlock()

	if _, _, _, incomplete := captureArtifactSnapshot(); !incomplete {
		t.Fatal("expected incomplete=true after a failed scan drops scan health, even though the index stays trusted")
	}
}

// A scan of a fully readable tree is complete and marks the index trusted.
func TestScanLocalArtifacts_CompleteMarksTrusted(t *testing.T) {
	setupScanLogger(t)
	oldMonitor := prometheusMonitor
	prometheusMonitor = &PrometheusMonitor{artifactIndex: make(map[string]*ClipInfo)}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	base := t.TempDir() // empty but existing base: all sub-dirs absent → complete
	_, _, complete := scanLocalArtifacts(base)
	if !complete {
		t.Fatal("expected complete=true for a readable (empty) tree")
	}
	prometheusMonitor.mutex.RLock()
	trusted := prometheusMonitor.artifactIndexTrusted
	prometheusMonitor.mutex.RUnlock()
	if !trusted {
		t.Fatal("expected artifactIndexTrusted=true after a complete scan")
	}
}

// A directory-read failure makes the scan incomplete; the last-good index must be RETAINED rather
// than truncated, so a transient IO error can never orphan live copies at Foghorn.
func TestScanLocalArtifacts_IncompleteRetainsLastGood(t *testing.T) {
	setupScanLogger(t)
	if os.Geteuid() == 0 {
		t.Skip("permission-based unreadable-dir failure cannot be simulated as root")
	}
	oldMonitor := prometheusMonitor
	prometheusMonitor = &PrometheusMonitor{
		artifactIndex:        map[string]*ClipInfo{"lastgoodhash0001": {FilePath: "/x", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP}},
		artifactIndexTrusted: true,
	}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	base := t.TempDir()
	clipsDir := filepath.Join(base, "clips")
	streamDir := filepath.Join(clipsDir, "stream-a")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Make the per-stream subdir unreadable so scanClipsDirectory fails its listing.
	if err := os.Chmod(streamDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(streamDir, 0o755) })

	_, _, complete := scanLocalArtifacts(base)
	if complete {
		t.Fatal("expected complete=false when a stream subdir is unreadable")
	}

	prometheusMonitor.mutex.RLock()
	_, retained := prometheusMonitor.artifactIndex["lastgoodhash0001"]
	prometheusMonitor.mutex.RUnlock()
	if !retained {
		t.Fatal("last-good index entry was dropped by an incomplete scan (inventory truncated)")
	}
}

// A missing storage ROOT (unmounted disk) must make the scan incomplete and retain the last-good index
// rather than report an authoritative EMPTY inventory, which would orphan every live copy at Foghorn.
func TestScanLocalArtifacts_MissingRootIncompleteNotEmpty(t *testing.T) {
	setupScanLogger(t)
	oldMonitor := prometheusMonitor
	prometheusMonitor = &PrometheusMonitor{
		artifactIndex:        map[string]*ClipInfo{"lastgoodhash0001": {FilePath: "/x", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP}},
		artifactIndexTrusted: true,
	}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	// A path that does not exist stands in for an unmounted storage disk.
	missing := filepath.Join(t.TempDir(), "not-mounted")
	_, count, complete := scanLocalArtifacts(missing)
	if complete {
		t.Fatal("expected complete=false for a missing storage root")
	}
	if count != 0 {
		t.Fatalf("expected 0 scanned artifacts, got %d", count)
	}

	prometheusMonitor.mutex.RLock()
	_, retained := prometheusMonitor.artifactIndex["lastgoodhash0001"]
	trusted := prometheusMonitor.artifactIndexTrusted
	prometheusMonitor.mutex.RUnlock()
	if !retained {
		t.Fatal("last-good index entry was dropped for a missing root (inventory truncated to empty)")
	}
	if !trusted {
		t.Fatal("expected artifactIndexTrusted to remain true (last-good retained, not replaced by empty)")
	}
}

// A candidate artifact younger than fileStabilityThreshold is skipped for stability, but a transient
// young file is NOT a traversal failure: it must NOT cordon the whole node (complete stays true, scan
// stays healthy). If the artifact was ALREADY reported (a rewritten/re-finalized live copy), it is
// RETAINED from the last-good index so it is never dropped; a brand-new young file is omitted until it
// stabilises. Only a traversal/mount failure — never a routine young file — cordons the node.
func TestScanLocalArtifacts_YoungFileDoesNotCordonRetainsPrior(t *testing.T) {
	setupScanLogger(t)
	youngHash := "aabbccddeeff001122"
	oldMonitor := prometheusMonitor
	// Seed the prior index with the SAME hash the young on-disk file will have, simulating a rewritten
	// live copy that must be retained rather than dropped.
	prometheusMonitor = &PrometheusMonitor{
		artifactIndex: map[string]*ClipInfo{
			youngHash: {FilePath: "/prior/aabbcc.mp4", SizeBytes: 4096, ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD},
		},
		artifactIndexTrusted: true,
		artifactScanHealthy:  true,
	}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	// Keep the default threshold (10s): a file written just now is too young to be considered stable.
	base := t.TempDir()
	vodDir := filepath.Join(base, "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vodDir, youngHash+".mp4"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	_, count, complete := scanLocalArtifacts(base)
	if !complete {
		t.Fatal("a young file is not a traversal failure; the scan must stay complete (not cordon the whole node)")
	}
	if count != 1 {
		t.Fatalf("a young file already in the index must be RETAINED from last-good (count 1), got %d", count)
	}

	prometheusMonitor.mutex.RLock()
	_, retained := prometheusMonitor.artifactIndex[youngHash]
	healthy := prometheusMonitor.artifactScanHealthy
	prometheusMonitor.mutex.RUnlock()
	if !retained {
		t.Fatal("a rewritten young file already reported must be retained, not dropped")
	}
	if !healthy {
		t.Fatal("a young-file skip must NOT mark the scan unhealthy (only traversal/mount failures cordon)")
	}
}

func TestScanVODDirectory_Empty(t *testing.T) {
	setupScanLogger(t)

	vodDir := filepath.Join(t.TempDir(), "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	size, count, _ := scanVODDirectory(vodDir, idx, nil)

	if size != 0 || count != 0 {
		t.Fatalf("expected 0/0, got size=%d count=%d", size, count)
	}
	if len(idx) != 0 {
		t.Fatalf("expected empty index, got %d entries", len(idx))
	}
}

func TestScanVODDirectory_NonExistent(t *testing.T) {
	setupScanLogger(t)
	idx := make(map[string]*ClipInfo)
	size, count, _ := scanVODDirectory("/nonexistent/vod", idx, nil)
	if size != 0 || count != 0 {
		t.Fatalf("expected 0/0 for non-existent dir, got %d/%d", size, count)
	}
}

func TestScanVODDirectory_WithFiles(t *testing.T) {
	setupScanLogger(t)

	// Need to make fileStabilityThreshold very small for tests
	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	vodDir := filepath.Join(t.TempDir(), "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid VOD hash (18+ hex chars)
	hash := "aabbccddeeff001122"
	if err := os.WriteFile(filepath.Join(vodDir, hash+".mp4"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	// Invalid (short hash) — should be skipped
	if err := os.WriteFile(filepath.Join(vodDir, "short.mp4"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	// Directory — should be skipped
	if err := os.MkdirAll(filepath.Join(vodDir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// No extension — should be skipped
	if err := os.WriteFile(filepath.Join(vodDir, "aabbccddeeff001133"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	size, count, _ := scanVODDirectory(vodDir, idx, nil)

	if count != 1 {
		t.Fatalf("expected 1 artifact, got %d", count)
	}
	if size != 4096 {
		t.Fatalf("expected 4096 bytes, got %d", size)
	}
	info, ok := idx[hash]
	if !ok {
		t.Fatal("expected hash in index")
	}
	if info.Format != "mp4" {
		t.Fatalf("expected format 'mp4', got %q", info.Format)
	}
	if info.ArtifactType != ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD {
		t.Fatalf("expected VOD artifact type, got %v", info.ArtifactType)
	}
}

func TestScanVODDirectory_DuplicateHashKeepsFirstSortedFile(t *testing.T) {
	setupScanLogger(t)

	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	vodDir := filepath.Join(t.TempDir(), "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	if err := os.WriteFile(filepath.Join(vodDir, hash+".mp4"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vodDir, hash+".webm"), make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	size, count, _ := scanVODDirectory(vodDir, idx, nil)

	if count != 1 {
		t.Fatalf("expected one indexed artifact, got %d", count)
	}
	if size != 4096 {
		t.Fatalf("expected duplicate file to be ignored, got size=%d", size)
	}
	info, ok := idx[hash]
	if !ok {
		t.Fatal("expected hash in index")
	}
	if info.Format != "mp4" {
		t.Fatalf("format = %q, want mp4", info.Format)
	}
}

func TestMarkLocalDtshPresentVODUpdatesArtifactIndex(t *testing.T) {
	oldMonitor := prometheusMonitor
	prometheusMonitor = &PrometheusMonitor{artifactIndex: make(map[string]*ClipInfo)}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	base := t.TempDir()
	vodDir := filepath.Join(base, "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hash := "aabbccddeeff001122"
	mediaPath := filepath.Join(vodDir, hash+".mkv")
	if err := os.WriteFile(mediaPath, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	dtshPath := mediaPath + ".dtsh"
	if err := os.WriteFile(dtshPath, validDTSHBytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	markLocalDtshPresent("vod", hash, dtshPath)

	info := prometheusMonitor.artifactIndex[hash]
	if info == nil {
		t.Fatal("expected VOD artifact index entry")
	}
	if !info.HasDtsh {
		t.Fatal("expected HasDtsh=true")
	}
	if info.FilePath != mediaPath {
		t.Fatalf("file path = %q, want %q", info.FilePath, mediaPath)
	}
	if info.ArtifactType != ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD {
		t.Fatalf("artifact type = %v, want VOD", info.ArtifactType)
	}
}

func TestMarkLocalDtshPresentClipInfersStream(t *testing.T) {
	oldMonitor := prometheusMonitor
	prometheusMonitor = &PrometheusMonitor{artifactIndex: make(map[string]*ClipInfo)}
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	base := t.TempDir()
	streamDir := filepath.Join(base, "clips", "stream-a")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hash := "bbccddeeff00112233"
	mediaPath := filepath.Join(streamDir, hash+".mp4")
	if err := os.WriteFile(mediaPath, make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	dtshPath := mediaPath + ".dtsh"
	if err := os.WriteFile(dtshPath, validDTSHBytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	markLocalDtshPresent("clip", hash, dtshPath)

	info := prometheusMonitor.artifactIndex[hash]
	if info == nil {
		t.Fatal("expected clip artifact index entry")
	}
	if info.StreamName != "stream-a" {
		t.Fatalf("stream name = %q, want stream-a", info.StreamName)
	}
	if !info.HasDtsh {
		t.Fatal("expected HasDtsh=true")
	}
	if info.ArtifactType != ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP {
		t.Fatalf("artifact type = %v, want CLIP", info.ArtifactType)
	}
}

func TestScanClipsDirectory_Empty(t *testing.T) {
	setupScanLogger(t)
	clipsDir := filepath.Join(t.TempDir(), "clips")
	if err := os.MkdirAll(clipsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	size, count, _ := scanClipsDirectory(clipsDir, idx, nil)
	if size != 0 || count != 0 {
		t.Fatalf("expected 0/0, got %d/%d", size, count)
	}
}

func TestScanClipsDirectory_NonExistent(t *testing.T) {
	setupScanLogger(t)
	idx := make(map[string]*ClipInfo)
	size, count, _ := scanClipsDirectory("/nonexistent/clips", idx, nil)
	if size != 0 || count != 0 {
		t.Fatalf("expected 0/0 for non-existent dir, got %d/%d", size, count)
	}
}

func TestScanClipsDirectory_NestedStreamDirs(t *testing.T) {
	setupScanLogger(t)

	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	base := t.TempDir()
	clipsDir := filepath.Join(base, "clips")
	streamDir := filepath.Join(clipsDir, "my-stream")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	content := make([]byte, 2048)
	if err := os.WriteFile(filepath.Join(streamDir, hash+".mp4"), content, 0o644); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	size, count, _ := scanClipsDirectory(clipsDir, idx, nil)

	if count != 1 {
		t.Fatalf("expected 1 clip, got %d", count)
	}
	if size != 2048 {
		t.Fatalf("expected 2048 bytes, got %d", size)
	}
	info := idx[hash]
	if info == nil {
		t.Fatal("expected hash in index")
	}
	if info.StreamName != "my-stream" {
		t.Fatalf("expected stream name 'my-stream', got %q", info.StreamName)
	}
	if info.ArtifactType != ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP {
		t.Fatalf("expected CLIP type, got %v", info.ArtifactType)
	}
}

func TestScanClipsDirectory_WithDtsh(t *testing.T) {
	setupScanLogger(t)

	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	base := t.TempDir()
	clipsDir := filepath.Join(base, "clips")
	streamDir := filepath.Join(clipsDir, "stream-a")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	if err := os.WriteFile(filepath.Join(streamDir, hash+".mp4"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(streamDir, hash+".mp4.dtsh"), validDTSHBytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	scanClipsDirectory(clipsDir, idx, nil)

	info := idx[hash]
	if info == nil {
		t.Fatal("expected hash in index")
	}
	if !info.HasDtsh {
		t.Fatal("expected HasDtsh=true")
	}
}

func TestScanDVRDirectory_NestedStructure(t *testing.T) {
	setupScanLogger(t)

	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	base := t.TempDir()
	dvrDir := filepath.Join(base, "dvr")
	dvrHash := "aabbccddeeff001122"
	recordingDir := filepath.Join(dvrDir, "stream-1", dvrHash)
	segmentsDir := filepath.Join(recordingDir, "segments")
	if err := os.MkdirAll(segmentsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create manifest
	manifest := "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:6.0,\nsegments/chunk000.ts\n#EXTINF:6.0,\nsegments/chunk001.ts\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(filepath.Join(recordingDir, dvrHash+".m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create segment files
	if err := os.WriteFile(filepath.Join(segmentsDir, "chunk000.ts"), make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segmentsDir, "chunk001.ts"), make([]byte, 3000), 0o644); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	size, count, _ := scanDVRDirectory(dvrDir, idx)

	if count != 1 {
		t.Fatalf("expected 1 DVR artifact, got %d", count)
	}
	// manifest size + 5000 + 3000
	manifestSize := int64(len(manifest))
	expectedSize := uint64(manifestSize) + 5000 + 3000
	if size != expectedSize {
		t.Fatalf("expected %d total bytes, got %d", expectedSize, size)
	}
	info := idx[dvrHash]
	if info == nil {
		t.Fatal("expected DVR hash in index")
	}
	if info.Format != "m3u8" {
		t.Fatalf("expected format 'm3u8', got %q", info.Format)
	}
	if info.SegmentCount != 2 {
		t.Fatalf("expected 2 segments, got %d", info.SegmentCount)
	}
	if info.ArtifactType != ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR {
		t.Fatalf("expected DVR type, got %v", info.ArtifactType)
	}
}

func TestScanDVRDirectory_NonExistent(t *testing.T) {
	setupScanLogger(t)
	idx := make(map[string]*ClipInfo)
	size, count, _ := scanDVRDirectory("/nonexistent/dvr", idx)
	if size != 0 || count != 0 {
		t.Fatalf("expected 0/0, got %d/%d", size, count)
	}
}

func TestScanDVRDirectory_WithDtsh(t *testing.T) {
	setupScanLogger(t)

	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	base := t.TempDir()
	dvrDir := filepath.Join(base, "dvr")
	dvrHash := "aabbccddeeff001122"
	recordingDir := filepath.Join(dvrDir, "stream-1", dvrHash)
	if err := os.MkdirAll(recordingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := "#EXTM3U\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(filepath.Join(recordingDir, dvrHash+".m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recordingDir, dvrHash+".dtsh"), validDTSHBytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	idx := make(map[string]*ClipInfo)
	scanDVRDirectory(dvrDir, idx)

	if !idx[dvrHash].HasDtsh {
		t.Fatal("expected HasDtsh=true for DVR with .dtsh file")
	}
}

func TestIsHex(t *testing.T) {
	if !isHex("aabbccdd") {
		t.Fatal("expected valid hex")
	}
	if isHex("") {
		t.Fatal("expected empty string to be invalid hex")
	}
	if isHex("xyz123") {
		t.Fatal("expected non-hex chars to fail")
	}
	// Odd-length hex should fail (hex.DecodeString requires even length)
	if isHex("abc") {
		t.Fatal("expected odd-length hex to fail")
	}
}

func TestCalculateDVRSegmentSize(t *testing.T) {
	oldThreshold := fileStabilityThreshold
	fileStabilityThreshold = 0
	t.Cleanup(func() { fileStabilityThreshold = oldThreshold })

	base := t.TempDir()
	segDir := filepath.Join(base, "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := "#EXTM3U\n#EXTINF:6.0,\nsegments/a.ts\n#EXTINF:6.0,\nsegments/b.ts\n"
	manifestPath := filepath.Join(base, "manifest.m3u8")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "a.ts"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "b.ts"), make([]byte, 2000), 0o644); err != nil {
		t.Fatal(err)
	}

	size, count := calculateDVRSegmentSize(manifestPath, base)
	if count != 2 {
		t.Fatalf("expected 2 segments, got %d", count)
	}
	if size != 3000 {
		t.Fatalf("expected 3000 bytes, got %d", size)
	}
}

func TestCalculateDVRSegmentSize_MissingManifest(t *testing.T) {
	size, count := calculateDVRSegmentSize("/nonexistent/manifest.m3u8", "/nonexistent")
	if size != 0 || count != 0 {
		t.Fatalf("expected 0/0, got %d/%d", size, count)
	}
}

// --- GetStoredArtifacts ---

func TestGetStoredArtifacts_NilMonitor(t *testing.T) {
	old := prometheusMonitor
	prometheusMonitor = nil
	t.Cleanup(func() { prometheusMonitor = old })

	artifacts := GetStoredArtifacts()
	if artifacts != nil {
		t.Fatalf("expected nil for nil monitor, got %v", artifacts)
	}
}

func TestGetStoredArtifacts_WithIndex(t *testing.T) {
	old := prometheusMonitor
	t.Cleanup(func() { prometheusMonitor = old })

	now := time.Now()
	prometheusMonitor = &PrometheusMonitor{
		artifactIndex: map[string]*ClipInfo{
			"hash-a": {
				FilePath:     "/data/clips/hash-a.mp4",
				StreamName:   "stream-1",
				Format:       "mp4",
				SizeBytes:    4096,
				CreatedAt:    now,
				HasDtsh:      true,
				AccessCount:  5,
				LastAccessed: now,
				ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP,
			},
		},
	}

	artifacts := GetStoredArtifacts()
	if len(artifacts) != 1 {
		t.Fatalf("expected 1 artifact, got %d", len(artifacts))
	}
	a := artifacts[0]
	if a.ClipHash != "hash-a" {
		t.Fatalf("expected hash-a, got %q", a.ClipHash)
	}
	if a.Format != "mp4" {
		t.Fatalf("expected mp4, got %q", a.Format)
	}
	if !a.HasDtsh {
		t.Fatal("expected HasDtsh=true")
	}
	if a.AccessCount != 5 {
		t.Fatalf("expected access count 5, got %d", a.AccessCount)
	}
}

// --- enrichNodeLifecycleTrigger ---

func TestEnrichNodeLifecycleTrigger_Capabilities(t *testing.T) {
	trigger := &ipcpb.MistTrigger{
		TriggerPayload: &ipcpb.MistTrigger_NodeLifecycleUpdate{
			NodeLifecycleUpdate: &ipcpb.NodeLifecycleUpdate{
				NodeId: "node-1",
			},
		},
	}

	enrichNodeLifecycleTrigger(trigger, "1", "true", "0", "false", []string{"ingest", "edge"})

	nlu := trigger.GetNodeLifecycleUpdate()
	caps := nlu.Capabilities
	if caps == nil {
		t.Fatal("expected capabilities to be set")
	}
	if !caps.Ingest {
		t.Fatal("expected ingest=true")
	}
	if !caps.Edge {
		t.Fatal("expected edge=true")
	}
	if caps.Storage {
		t.Fatal("expected storage=false")
	}
	if caps.Processing {
		t.Fatal("expected processing=false")
	}
	if len(caps.Roles) != 2 {
		t.Fatalf("expected 2 roles, got %d", len(caps.Roles))
	}
}

func TestEnrichNodeLifecycleTrigger_NilPayload(t *testing.T) {
	trigger := &ipcpb.MistTrigger{}
	// Should not panic
	enrichNodeLifecycleTrigger(trigger, "1", "1", "1", "1", nil)
}

// --- safeInt32 (if exported or reachable) & JSON round-trip helpers ---

func TestStreamAPIToMistTrigger_TrackDetailsJSON(t *testing.T) {
	tracks := []map[string]interface{}{
		{"type": "video", "codec": "H264", "height": 1080},
	}

	trigger := convertStreamAPIToMistTrigger("n", "s", "s", nil, nil, tracks, 1, logging.NewLogger())
	slu := trigger.GetStreamLifecycleUpdate()

	if slu.GetTrackDetailsJson() == "" {
		t.Fatal("expected track details JSON")
	}
	var decoded []map[string]interface{}
	if err := json.Unmarshal([]byte(slu.GetTrackDetailsJson()), &decoded); err != nil {
		t.Fatalf("failed to decode track details JSON: %v", err)
	}
	if len(decoded) != 1 {
		t.Fatalf("expected 1 track in JSON, got %d", len(decoded))
	}
}

func TestMistAPIHasPlayableBufferUsesBufferedMedia(t *testing.T) {
	cases := []struct {
		name   string
		health map[string]any
		tracks []map[string]any
		want   bool
	}{
		{"video only with HLS warning", map[string]any{"buffer": 56_000.0, "issues": "HLSnoaudio!"}, []map[string]any{{"type": "video", "codec": "H264"}}, true},
		{"audio only", map[string]any{"buffer": 1.0}, []map[string]any{{"type": "audio", "codec": "AAC"}}, true},
		{"track buffer fallback", map[string]any{}, []map[string]any{{"type": "video", "codec": "H264", "buffer": 500}}, true},
		{"unbuffered media", map[string]any{"buffer": 0.0}, []map[string]any{{"type": "video", "codec": "H264"}}, false},
		{"jpeg thumbnail only", map[string]any{"buffer": 56_000.0}, []map[string]any{{"type": "video", "codec": "JPEG"}}, false},
		{"metadata only", map[string]any{"buffer": 56_000.0}, []map[string]any{{"type": "meta", "codec": "JSON"}}, false},
	}
	for _, tc := range cases {
		if got := mistAPIHasPlayableBuffer(tc.health, tc.tracks); got != tc.want {
			t.Fatalf("%s: got %t want %t", tc.name, got, tc.want)
		}
	}
}

func TestConvertStreamAPIToMistTriggerReportsPlayabilityWithoutInventingBufferState(t *testing.T) {
	before := time.Now().UnixMilli()
	trigger := convertStreamAPIToMistTrigger("edge-1", "live+abc", "abc",
		map[string]any{"status": "Waiting for data", "inputs": 1.0, "viewers": 0.0},
		map[string]any{"buffer": 120000.0, "issues": "HLSnoaudio!"},
		[]map[string]any{{"type": "video", "codec": "H264"}}, 1, logging.NewLogger())
	slu := trigger.GetStreamLifecycleUpdate()
	if slu == nil || slu.BufferPlayable == nil || !slu.GetBufferPlayable() {
		t.Fatalf("expected playable buffer level on the report, got %+v", slu)
	}
	if slu.BufferState != nil {
		t.Fatalf("periodic report invented native buffer state %q", slu.GetBufferState())
	}
	if sampled := slu.GetBufferSampledUnixMillis(); sampled < before || sampled > time.Now().UnixMilli() {
		t.Fatalf("buffer sample time %d outside the poll window", sampled)
	}
}

func TestMistKiBMemoryReachesLifecycleAsBytes(t *testing.T) {
	pm := &PrometheusMonitor{baseURL: "http://mist.invalid"}
	update := pm.convertNodeAPIToMistTrigger("memory-units", map[string]interface{}{"mem_total": float64(16 * 1024 * 1024), "mem_used": float64(4 * 1024 * 1024), "shm_total": float64(2 * 1024 * 1024), "shm_used": float64(1024 * 1024)}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if update.GetRamMax() != 16*1024*1024*1024 || update.GetRamCurrent() != 4*1024*1024*1024 || update.GetShmTotalBytes() != 2*1024*1024*1024 || update.GetShmUsedBytes() != 1024*1024*1024 {
		t.Fatalf("Mist KiB leaked into byte-valued lifecycle: %+v", update)
	}
}

func TestLifecycleReportsContainerProcessingBudget(t *testing.T) {
	pm := &PrometheusMonitor{memorySnapshot: func() (uint64, uint64, error) { return 3 * 1024 * memoryMiB, 2 * 1024 * memoryMiB, nil }}
	update := pm.convertNodeAPIToMistTrigger("container", map[string]interface{}{"mem_total": float64(16 * 1024 * 1024)}, logging.NewLogger()).GetNodeLifecycleUpdate()
	if update.ProcessingMemoryBudgetBytes == nil || update.GetProcessingMemoryBudgetBytes() != 2560*memoryMiB {
		t.Fatalf("host memory replaced effective processing budget: %+v", update)
	}
	if update.GetRamMax() != 16*1024*1024*1024 {
		t.Fatalf("physical memory display corrupted: %d", update.GetRamMax())
	}
}
