package handlers

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

func TestIsHLSSource_M3U8Extension(t *testing.T) {
	got := isHLSSource("https://bucket.s3.amazonaws.com/recordings/abc123.m3u8", nil)
	if !got {
		t.Fatal("expected true for .m3u8 URL")
	}
}

func TestIsHLSSource_SegmentURLsParam(t *testing.T) {
	params := map[string]string{
		"segment_urls": "seg0.ts=https://presigned/seg0\nseg1.ts=https://presigned/seg1",
	}
	got := isHLSSource("https://bucket.s3.amazonaws.com/recordings/abc123.mp4", params)
	if !got {
		t.Fatal("expected true when segment_urls param is present")
	}
}

func TestIsHLSSource_RegularFile(t *testing.T) {
	got := isHLSSource("https://bucket.s3.amazonaws.com/recordings/abc123.mp4", nil)
	if got {
		t.Fatal("expected false for .mp4 URL with no params")
	}
}

func TestCleanupProcessingStagePathRemovesDerivedSidecars(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "processing", "artifact.mkv")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, path + ".dtsh", path + ".gop"} {
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(path+".blocks", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".blocks", "00000000.block"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cleanupProcessingStagePath(logrus.NewEntry(logrus.New()), path)

	for _, file := range []string{path, path + ".dtsh", path + ".gop", path + ".blocks"} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("%s still exists or stat failed with %v", file, err)
		}
	}
}

func isolateProcessingOverrideState(t *testing.T) {
	t.Helper()
	processingProcessOverridesMu.Lock()
	previousOverrides := processingProcessOverrides
	previousRecords := processingOverrideRecords
	previousDir := processingOverrideStateDir
	previousLogger := processingOverrideLogger
	processingProcessOverrides = map[string]string{}
	processingOverrideRecords = map[string]processingOverrideRecord{}
	processingOverrideStateDir = ""
	processingOverrideLogger = nil
	processingProcessOverridesMu.Unlock()
	t.Cleanup(func() {
		processingProcessOverridesMu.Lock()
		processingProcessOverrides = previousOverrides
		processingOverrideRecords = previousRecords
		processingOverrideStateDir = previousDir
		processingOverrideLogger = previousLogger
		processingProcessOverridesMu.Unlock()
	})
}

func TestProcessingOverrideSurvivesHandlerRestart(t *testing.T) {
	isolateProcessingOverrideState(t)

	stateDir := t.TempDir()
	testLogger := logrus.New()
	_ = NewProcessingJobHandler(testLogger, "", t.TempDir(), stateDir)
	const streamName = "processing+restart-proof"
	const processesJSON = `[{"process":"AV","codec":"H264"}]`
	if err := setProcessingProcessOverride(streamName, processesJSON, "job-restart-proof", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("persist processing override: %v", err)
	}

	processingProcessOverridesMu.Lock()
	processingProcessOverrides = map[string]string{}
	processingProcessOverridesMu.Unlock()
	_ = NewProcessingJobHandler(testLogger, "", t.TempDir(), stateDir)

	got, ok := getProcessingProcessOverride(streamName)
	if !ok || got != processesJSON {
		t.Fatalf("restored override = %q, %v; want %q, true", got, ok, processesJSON)
	}
	clearProcessingProcessOverride(streamName)
}

func TestProcessingOverrideCleanupIsOwnerFenced(t *testing.T) {
	isolateProcessingOverrideState(t)
	stateDir := t.TempDir()
	_ = NewProcessingJobHandler(logrus.New(), "", t.TempDir(), stateDir)
	const streamName = "processing+owner-fence"
	const processesJSON = `[{"process":"AV","codec":"H264"}]`
	if err := setProcessingProcessOverride(streamName, processesJSON, "new-job", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	clearProcessingProcessOverride(streamName, "old-job")
	if got, ok := getProcessingProcessOverride(streamName); !ok || got != processesJSON {
		t.Fatalf("stale cleanup removed successor override: got %q ok:%v", got, ok)
	}
	overridePath := processingOverridePath(filepath.Join(stateDir, "processing-overrides"), streamName)
	if _, err := os.Stat(overridePath); err != nil {
		t.Fatalf("stale cleanup removed durable successor override: %v", err)
	}
	processingProcessOverridesMu.Lock()
	processingProcessOverrides = map[string]string{}
	processingOverrideRecords = map[string]processingOverrideRecord{}
	processingProcessOverridesMu.Unlock()
	clearProcessingProcessOverride(streamName, "old-job")
	if _, err := os.Stat(overridePath); err != nil {
		t.Fatalf("stale cleanup removed durable successor without memory state: %v", err)
	}
	_ = NewProcessingJobHandler(logrus.New(), "", t.TempDir(), stateDir)
	if got, ok := getProcessingProcessOverride(streamName); !ok || got != processesJSON {
		t.Fatalf("durable successor was not restored after fenced cleanup: got %q ok:%v", got, ok)
	}
	clearProcessingProcessOverride(streamName, "new-job")
	if _, ok := getProcessingProcessOverride(streamName); ok {
		t.Fatal("owner cleanup left override installed")
	}
	if _, err := os.Stat(overridePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner cleanup left durable override: %v", err)
	}
}

func TestProcessingOverrideExpiryPreservesPendingJob(t *testing.T) {
	isolateProcessingOverrideState(t)
	stateDir := t.TempDir()
	_ = NewProcessingJobHandler(logrus.New(), "", t.TempDir(), stateDir)
	const streamName = "processing+pending-expired-policy"
	const jobID = "job-pending"
	if err := setProcessingProcessOverride(streamName, "[]", jobID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	processingProcessOverridesMu.Lock()
	record := processingOverrideRecords[streamName]
	record.ExpiresAt = time.Now().Add(-time.Minute)
	processingOverrideRecords[streamName] = record
	processingProcessOverridesMu.Unlock()
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(processingOverridePath(filepath.Join(stateDir, "processing-overrides"), streamName), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, claimed := claimPendingJob(streamName, jobID); !claimed {
		t.Fatal("claim pending processing job")
	}
	t.Cleanup(func() { releasePendingJob(streamName, jobID) })

	reconcileExpiredProcessingOverrides(map[string]interface{}{}, time.Now())
	if _, ok := getProcessingProcessOverride(streamName); !ok {
		t.Fatal("expiry reconciliation removed the policy of a pending job")
	}

	releasePendingJob(streamName, jobID)
	reconcileExpiredProcessingOverrides(map[string]interface{}{}, time.Now())
	if _, ok := getProcessingProcessOverride(streamName); ok {
		t.Fatal("expiry reconciliation retained an inactive expired policy")
	}
}

func TestProcessingOverrideSetterRecordExpiresThroughRealReconciler(t *testing.T) {
	isolateProcessingOverrideState(t)
	stateDir := t.TempDir()
	_ = NewProcessingJobHandler(logrus.New(), "", t.TempDir(), stateDir)
	const streamName = "processing+setter-expiry"
	expiresAt := time.Now().Add(time.Minute)
	if err := setProcessingProcessOverride(streamName, `[{"process":"AV"}]`, "job-expired", expiresAt); err != nil {
		t.Fatal(err)
	}

	path := processingOverridePath(filepath.Join(stateDir, "processing-overrides"), streamName)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("setter did not persist override: %v", err)
	}
	reconcileExpiredProcessingOverrides(map[string]interface{}{}, expiresAt.Add(time.Second))
	if _, ok := getProcessingProcessOverride(streamName); ok {
		t.Fatal("real setter record survived expiry reconciliation")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("real setter record remained on disk after expiry: %v", err)
	}
}

func TestProcessingOverrideExpiryCannotDeleteReplacement(t *testing.T) {
	isolateProcessingOverrideState(t)
	stateDir := t.TempDir()
	_ = NewProcessingJobHandler(logrus.New(), "", t.TempDir(), stateDir)
	const streamName = "processing+expiry-replacement"
	if err := setProcessingProcessOverride(streamName, `[{"process":"old"}]`, "old-job", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	processingProcessOverridesMu.Lock()
	expected := processingOverrideRecords[streamName]
	expected.ExpiresAt = time.Now().Add(-time.Minute)
	processingOverrideRecords[streamName] = expected
	processingProcessOverridesMu.Unlock()
	encoded, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	path := processingOverridePath(filepath.Join(stateDir, "processing-overrides"), streamName)
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}

	const replacement = `[{"process":"new"}]`
	if err := setProcessingProcessOverride(streamName, replacement, "new-job", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	clearExpiredProcessingProcessOverride(streamName, expected, time.Now())
	if got, ok := getProcessingProcessOverride(streamName); !ok || got != replacement {
		t.Fatalf("stale expiry cleanup removed replacement: got %q ok:%v", got, ok)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stale expiry cleanup removed durable replacement: %v", err)
	}
}

func TestProcessingOverrideRestoreIsolatesCorruptRecords(t *testing.T) {
	isolateProcessingOverrideState(t)
	stateDir := t.TempDir()
	testLogger := logrus.New()
	_ = NewProcessingJobHandler(testLogger, "", t.TempDir(), stateDir)
	const streamName = "processing+valid"
	const processesJSON = `[{"process":"AV","codec":"H264"}]`
	if err := setProcessingProcessOverride(streamName, processesJSON, "job-valid", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(stateDir, "processing-overrides", "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	interruptedPath := filepath.Join(stateDir, "processing-overrides", ".processing-override-interrupted")
	if err := os.WriteFile(interruptedPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	processingProcessOverridesMu.Lock()
	processingProcessOverrides = map[string]string{}
	processingOverrideRecords = map[string]processingOverrideRecord{}
	processingProcessOverridesMu.Unlock()
	_ = NewProcessingJobHandler(testLogger, "", t.TempDir(), stateDir)
	if got, ok := getProcessingProcessOverride(streamName); !ok || got != processesJSON {
		t.Fatalf("valid record was lost after corrupt neighbor: %q, %v", got, ok)
	}
	if _, err := os.Stat(corruptPath); !os.IsNotExist(err) {
		t.Fatalf("corrupt record was not quarantined: %v", err)
	}
	if _, err := os.Stat(interruptedPath); !os.IsNotExist(err) {
		t.Fatalf("interrupted override write was not removed: %v", err)
	}
}

func TestProcessingOverrideExpiryWaitsForMistOwnershipReconciliation(t *testing.T) {
	isolateProcessingOverrideState(t)
	stateDir := t.TempDir()
	testLogger := logrus.New()
	_ = NewProcessingJobHandler(testLogger, "", t.TempDir(), stateDir)
	const streamName = "processing+still-running"
	if err := setProcessingProcessOverride(streamName, "[]", "job-live", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	expired := processingOverrideRecord{
		Version: 1, StreamName: streamName, ProcessesJSON: "[]", JobID: "job-live",
		CreatedAt: time.Now().Add(-2 * time.Hour), ExpiresAt: time.Now().Add(-time.Minute),
	}
	encoded, err := json.Marshal(expired)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(processingOverridePath(filepath.Join(stateDir, "processing-overrides"), streamName), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	processingProcessOverridesMu.Lock()
	processingProcessOverrides = map[string]string{}
	processingOverrideRecords = map[string]processingOverrideRecord{}
	processingProcessOverridesMu.Unlock()
	_ = NewProcessingJobHandler(testLogger, "", t.TempDir(), stateDir)
	if _, ok := getProcessingProcessOverride(streamName); !ok {
		t.Fatal("expired owned policy was deleted before Mist ownership could be checked")
	}
	reconcileExpiredProcessingOverrides(map[string]interface{}{streamName: map[string]interface{}{}}, time.Now())
	if _, ok := getProcessingProcessOverride(streamName); !ok {
		t.Fatal("active Mist processing policy was deleted")
	}
	reconcileExpiredProcessingOverrides(map[string]interface{}{}, time.Now())
	if _, ok := getProcessingProcessOverride(streamName); ok {
		t.Fatal("inactive expired processing policy was retained")
	}
}

func TestChapterFinalizeCleansProcessingStageOnBuildFailure(t *testing.T) {
	isolateProcessingOverrideState(t)
	dir := t.TempDir()
	h := NewProcessingJobHandler(logrus.New(), "", dir, dir)
	req := &ipcpb.ProcessingJobRequest{
		JobId:        "job-1",
		ArtifactHash: "chapter-fail",
	}
	var result *ipcpb.ProcessingJobResult

	h.handleChapterFinalize(req, func(msg *ipcpb.ControlMessage) {
		if payload := msg.GetProcessingJobResult(); payload != nil {
			result = payload
		}
	})

	if result == nil || result.GetStatus() != "failed" {
		t.Fatalf("result=%v want failed", result)
	}
	recoveryDir := filepath.Join(dir, "processing", "chapter-"+req.GetArtifactHash())
	if _, err := os.Stat(recoveryDir); !os.IsNotExist(err) {
		t.Fatalf("recovery dir still exists or stat failed with %v", err)
	}
}

func TestProcessingTracksCompleteAllowsMissingOptionalProcTracks(t *testing.T) {
	req := expectedProcessingTracks(`[{"process":"AV","codec":"opus","track_select":"audio=all&video=none&subtitle=none"},{"process":"Thumbs","track_select":"video=lowres"}]`)
	presence := processingTrackPresence{
		audioCodecs: map[string]bool{"AAC": true},
		videoCodecs: map[string]bool{"H264": true, "JPEG": true},
		metaCodecs:  map[string]bool{"thumbvtt": true},
		sourceMedia: true,
	}
	if !processingRequiredTracksReady(presence, req) {
		t.Fatal("expected source media to satisfy required readiness")
	}
	if processingTracksComplete(presence, req) {
		t.Fatal("expected missing optional opus track to leave enrichment incomplete")
	}

	presence.audioCodecs["opus"] = true
	if !processingTracksComplete(presence, req) {
		t.Fatal("expected source, opus, and thumbnail tracks to satisfy complete readiness")
	}
}

func TestProcessingTracksReadyRequiresExplicitRequiredTracks(t *testing.T) {
	req := expectedProcessingTracks(`[{"process":"AV","codec":"opus","track_select":"audio=all&video=none&subtitle=none","required":true}]`)
	presence := processingTrackPresence{
		audioCodecs: map[string]bool{"AAC": true},
		videoCodecs: map[string]bool{"H264": true},
		metaCodecs:  map[string]bool{},
		sourceMedia: true,
	}
	if processingRequiredTracksReady(presence, req) {
		t.Fatal("expected missing required opus track to block readiness")
	}

	presence.audioCodecs["opus"] = true
	if !processingRequiredTracksReady(presence, req) {
		t.Fatal("expected required opus track to satisfy readiness")
	}
}

func TestExpectedLocalAVVideoProcessesCountsVideoOnly(t *testing.T) {
	processes := `[
		{"process":"AV","codec":"h264","track_select":"video=maxbps&audio=none"},
		{"process":"AV","codec":"opus","track_select":"audio=all&video=none"},
		{"process":"AV","codec":"h265"},
		{"process":"Thumbs","track_select":"video=lowres"}
	]`
	if got := expectedLocalAVVideoProcesses(processes); got != 2 {
		t.Fatalf("expected %d local AV video processes, got %d", 2, got)
	}
}

func TestProcessAVFinalVideoReadyRequiresFinalVideoOutput(t *testing.T) {
	ready := ProcessAVSegmentCompleteEvent{
		TrackType:    "video",
		OutputCodec:  "libx264",
		OutputWidth:  640,
		OutputHeight: 360,
		OutputFrames: 100,
		IsFinal:      true,
	}
	if !processAVFinalVideoReady(ready) {
		t.Fatal("expected final video output to be ready")
	}
	if !processAVVideoProgress(ready) {
		t.Fatal("expected video output frames to count as progress")
	}

	for name, evt := range map[string]ProcessAVSegmentCompleteEvent{
		"non_final": {TrackType: "video", OutputCodec: "libx264", OutputWidth: 640, OutputHeight: 360, OutputFrames: 100},
		"audio":     {TrackType: "audio", OutputCodec: "libx264", OutputWidth: 640, OutputHeight: 360, OutputFrames: 100, IsFinal: true},
		"no_frames": {TrackType: "video", OutputCodec: "libx264", OutputWidth: 640, OutputHeight: 360, IsFinal: true},
		"no_dims":   {TrackType: "video", OutputCodec: "libx264", OutputFrames: 100, IsFinal: true},
	} {
		if processAVFinalVideoReady(evt) {
			t.Fatalf("%s should not count as ready", name)
		}
	}
	if processAVVideoProgress(ProcessAVSegmentCompleteEvent{TrackType: "audio", OutputFrames: 100}) {
		t.Fatal("audio output must not count as video progress")
	}
}

func TestInspectProcessingActiveStreamUsesHealthTracks(t *testing.T) {
	presence := inspectProcessingActiveStream(map[string]interface{}{
		"lastms": float64(33000),
		"health": map[string]interface{}{
			"audio_AAC_1ch_44100hz_1": map[string]interface{}{
				"codec":    "AAC",
				"channels": float64(1),
				"rate":     float64(44100),
			},
			"audio_opus_1ch_48000hz_2": map[string]interface{}{
				"codec": "opus",
			},
			"video_H264_640x360_0fps_0": map[string]interface{}{
				"codec":  "H264",
				"width":  float64(640),
				"height": float64(360),
				"kbits":  float64(2200),
			},
			"video_JPEG_160x90_0fps_3": map[string]interface{}{
				"codec": "JPEG",
			},
			"meta_thumbvtt_4": map[string]interface{}{
				"codec": "thumbvtt",
			},
		},
	})

	if !presence.sourceMedia {
		t.Fatal("expected source media to be detected")
	}
	for _, codec := range []string{"AAC", "opus"} {
		if !presence.audioCodecs[codec] {
			t.Fatalf("expected audio codec %s", codec)
		}
	}
	for _, codec := range []string{"H264", "JPEG"} {
		if !presence.videoCodecs[codec] {
			t.Fatalf("expected video codec %s", codec)
		}
	}
	if !presence.metaCodecs["thumbvtt"] {
		t.Fatal("expected thumbvtt metadata track")
	}
	if got := presence.outputs["duration_ms"]; got != "33000" {
		t.Fatalf("duration_ms = %q, want 33000", got)
	}
	if got := presence.outputs["resolution"]; got != "640x360" {
		t.Fatalf("resolution = %q, want 640x360", got)
	}
	if len(presence.videoTracks) != 1 || presence.videoTracks[0].height != 360 {
		t.Fatalf("videoTracks = %+v, want one 360p source track", presence.videoTracks)
	}
}

func TestExtractActiveStreamMetadataUsesLargestVideoAsSource(t *testing.T) {
	got := extractActiveStreamMetadata(map[string]interface{}{
		"lastms": float64(9000),
		"health": map[string]interface{}{
			"video_H264_640x360_0": map[string]interface{}{
				"codec":  "H264",
				"width":  float64(640),
				"height": float64(360),
			},
			"video_H264_2720x1750_1": map[string]interface{}{
				"codec":  "H264",
				"width":  float64(2720),
				"height": float64(1750),
			},
		},
	})

	if got["resolution"] != "2720x1750" {
		t.Fatalf("resolution = %q, want source-sized 2720x1750", got["resolution"])
	}
}

func TestParseProcessingMetaVideoTracksExcludesThumbnailsAndCarriesSpan(t *testing.T) {
	meta := map[string]interface{}{
		"meta": map[string]interface{}{
			"tracks": map[string]interface{}{
				"video_H264_1280x720_0": map[string]interface{}{
					"codec": "H264", "type": "video",
					"width": float64(1280), "height": float64(720),
					"firstms": float64(0), "lastms": float64(9000),
					"id": float64(7), "idx": float64(1),
				},
				"video_H264_640x360_1": map[string]interface{}{
					"codec": "H264", "type": "video",
					"width": float64(640), "height": float64(360),
					"firstms": float64(0), "lastms": float64(1700), // truncated
					"source": "video_1",
				},
				"video_JPEG_160x90_2":   map[string]interface{}{"codec": "JPEG", "type": "video"}, // thumbnail, excluded
				"audio_AAC_2ch_48000_3": map[string]interface{}{"codec": "AAC", "type": "audio"},
				"meta_thumbvtt_4":       map[string]interface{}{"codec": "thumbvtt", "type": "meta"},
			},
		},
	}
	tracks := parseProcessingMetaVideoTracks(meta)
	if len(tracks) != 2 {
		t.Fatalf("parseProcessingMetaVideoTracks = %d tracks, want 2 (JPEG/audio/meta excluded)", len(tracks))
	}
	var maxSpan, minSpan float64 = 0, 1 << 30
	for _, tr := range tracks {
		if s := tr.spanMs(); s > maxSpan {
			maxSpan = s
		}
		if s := tr.spanMs(); s < minSpan {
			minSpan = s
		}
	}
	if maxSpan != 9000 || minSpan != 1700 {
		t.Fatalf("spans = max %v min %v, want max 9000 (source) min 1700 (truncated rendition)", maxSpan, minSpan)
	}
	for _, tr := range tracks {
		if tr.height == 720 && (!tr.hasTrackID || tr.trackID != 7 || !tr.hasTrackIndex || tr.trackIndex != 1) {
			t.Fatalf("720p parsed track did not carry identity: %+v", tr)
		}
	}
	if got := parseProcessingMetaVideoTracks(map[string]interface{}{}); len(got) != 0 {
		t.Fatalf("parseProcessingMetaVideoTracks(empty) = %d, want 0", len(got))
	}
}

func TestProcessingTracksFromProtoCarriesRecordingEndSpan(t *testing.T) {
	width := int32(1280)
	height := int32(720)
	firstMs := int64(0)
	lastMs := int64(30000)
	trackID := int64(42)
	trackIndex := int32(3)
	tracks := processingTracksFromProto([]*ipcpb.StreamTrack{{
		TrackType:  "video",
		Codec:      "H264",
		Width:      &width,
		Height:     &height,
		FirstMs:    &firstMs,
		LastMs:     &lastMs,
		TrackId:    &trackID,
		TrackIndex: &trackIndex,
	}})
	if len(tracks) != 1 {
		t.Fatalf("tracks=%d, want 1", len(tracks))
	}
	if tracks[0].height != 720 || tracks[0].spanMs() != 30000 {
		t.Fatalf("unexpected track: %+v span=%v", tracks[0], tracks[0].spanMs())
	}
	if tracks[0].selector() != "3" {
		t.Fatalf("selector = %q, want unique track index 3", tracks[0].selector())
	}
}

// The track summary of a 30 s 480p Livepeer VOD job as Mist sends it: the
// source passthrough left the recording at 10.9 s once renditions existed, the
// same-height 480p rendition ran to the end. The source name Mist puts on each
// derived track must survive parsing, or the full rendition is taken for the
// source and the passthrough is judged a truncated rendition.
func TestRecordingEndSourceNamesSurviveIntoRenditionCheck(t *testing.T) {
	summary := `{"tracks":[` +
		`{"idx":0,"id":1,"selected":true,"type":"video","codec":"H264","width":854,"height":480,"firstms":0,"lastms":10933},` +
		`{"idx":1,"id":2,"selected":true,"type":"audio","codec":"AAC","firstms":0,"lastms":30016},` +
		`{"idx":2,"id":3,"selected":true,"type":"video","codec":"H264","width":854,"height":480,"firstms":0,"lastms":29933,"source":"video_H264_854x480_15fps_0"},` +
		`{"idx":3,"id":4,"selected":true,"type":"video","codec":"H264","width":640,"height":360,"firstms":0,"lastms":29933,"source":"video_H264_854x480_15fps_0"}]}`
	payload := []byte("processing+job1\n/tmp/out.mkv\nMistOutEBML\n10261530\n19\n1700000000\n1700000019\n30033\n0\n30033\nCLEAN_EOF\nend of stream\n" + summary + "\n")
	trig, err := mist.ParseTriggerToProtobuf(mist.TriggerRecordingEnd, payload, "node-1", logging.NewLogger())
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	tracks := processingTracksFromProto(trig.GetRecordingComplete().GetTracks())

	processes := `[{"process":"Livepeer","target_profiles":[{"name":"480p","height":480,"bitrate":1600000},{"name":"360p","height":360,"bitrate":900000}]}]`
	source := mist.SourceMediaInfo{Width: 854, Height: 480}
	if heights, err := mist.ExpectedVideoRenditions(processes, source); err != nil || len(heights) != 2 || heights[0].ShortSide != 480 {
		t.Fatalf("the ladder must request the same-height 480p rendition, got %v (%v)", heights, err)
	}
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	if !renditionsComplete(logrus.NewEntry(log), processes, tracks, source, 29933, 0, 30000) {
		t.Fatal("a complete ladder was refused: the early-ending source passthrough was taken for the 480p rendition")
	}
}

func TestRenditionsCompleteFromTracks(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	entry := logrus.NewEntry(log)
	const srcSpan = 9000.0
	// The ladder is expressed as short sides in either orientation.
	expected := []int{720, 360}
	// RECORDING_END names the source of every process output; the source
	// passthrough names none.
	src := func(w, h int, span float64) processingMetaVideoTrack {
		return processingMetaVideoTrack{codec: "H264", width: w, height: h, firstms: 0, lastms: span}
	}
	track := func(w, h int, span float64) processingMetaVideoTrack {
		tr := src(w, h, span)
		tr.source = "video_H264_1280x720_30fps_0"
		return tr
	}

	// Complete: source (720p) + full-length 720p and 360p renditions.
	full := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if !renditionsCompleteFromTracks(entry, expected, full, srcSpan) {
		t.Fatal("expected complete rendition set to pass")
	}

	// Missing 720p rendition: only the source 720p track exists, so the 720p
	// profile must NOT be satisfied by the excluded source track.
	missing720 := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if renditionsCompleteFromTracks(entry, expected, missing720, srcSpan) {
		t.Fatal("expected missing 720p rendition (only source at 720p) to fail")
	}

	// Truncated rendition: 360p ends far short of the source span.
	truncated := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(1280, 720, srcSpan), track(640, 360, 1700)}
	if renditionsCompleteFromTracks(entry, expected, truncated, srcSpan) {
		t.Fatal("expected truncated 360p rendition to fail")
	}

	// No tracks at all: incomplete (fail toward fallback), not complete.
	if renditionsCompleteFromTracks(entry, expected, nil, srcSpan) {
		t.Fatal("expected empty track set to be treated as incomplete")
	}

	// Within absolute tolerance: a rendition a few hundred ms short still passes.
	nearFull := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(1280, 720, srcSpan-500), track(640, 360, srcSpan-1500)}
	if !renditionsCompleteFromTracks(entry, expected, nearFull, srcSpan) {
		t.Fatal("expected renditions within the absolute span tolerance to pass")
	}
	roundedHeight := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(1280, 720, srcSpan), track(680, 392, srcSpan)}
	if !renditionsCompleteFromTracks(entry, expected, roundedHeight, srcSpan) {
		t.Fatal("expected renditions within the resolution rounding tolerance to pass")
	}

	// A recorded source track supplies an independent end when readiness has none.
	if !renditionsCompleteFromTracks(entry, expected, full, 0) {
		t.Fatal("expected complete rendition set to pass without an independent source span")
	}

	noSourceOutput := []processingMetaVideoTrack{track(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if renditionsCompleteFromTracks(entry, expected, noSourceOutput, 0) {
		t.Fatal("expected masked-source output with unknown source end to fail closed")
	}

	// A height that cannot be determined for a requested profile fails closed.
	undetermined := []int{0}
	if renditionsCompleteFromTracks(entry, undetermined, full, srcSpan) {
		t.Fatal("expected an undeterminable requested rendition height to fail closed")
	}

	// Partial readiness span must not bless a truncated rendition: readiness fired
	// early (1700ms snapshot), but the source passthrough track ran to its full 9s,
	// so the baseline is raised to the source track span and a short 360p still fails.
	partialReadiness := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(1280, 720, srcSpan), track(640, 360, 1700)}
	if renditionsCompleteFromTracks(entry, expected, partialReadiness, 1700) {
		t.Fatal("expected a truncated rendition to fail even when readiness captured only a partial span")
	}

	// Same partial readiness span, but full-length renditions: the source track span
	// proves the true length, so the complete set passes.
	partialReadinessFull := []processingMetaVideoTrack{src(1280, 720, srcSpan), track(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if !renditionsCompleteFromTracks(entry, expected, partialReadinessFull, 1700) {
		t.Fatal("expected full renditions to pass when the source track proves the full span despite a partial readiness span")
	}

	// A short same-height rendition listed before the source stays a rendition
	// and fails coverage; lineage, not order or span, says which is the source.
	shortSameHeightFirst := []processingMetaVideoTrack{track(1280, 720, 1700), src(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if renditionsCompleteFromTracks(entry, expected, shortSameHeightFirst, srcSpan) {
		t.Fatal("expected a truncated same-height rendition listed before the source passthrough to fail")
	}

	// The recording deselects the source passthrough once renditions exist, so it
	// can end far short of a complete same-height rendition. The passthrough is
	// the track without a source name, whatever its span.
	shortPassthrough := []processingMetaVideoTrack{src(1280, 720, 3000), track(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if !renditionsCompleteFromTracks(entry, expected, shortPassthrough, srcSpan) {
		t.Fatal("expected complete renditions to pass when the named source passthrough left the recording early")
	}
	// Staging: Livepeer masked the source before the recorder selected, so
	// every recorded track is a rendition naming its source. None of them may
	// be taken for the source, or the 720p rendition is judged missing.
	maskedSource := []processingMetaVideoTrack{track(1280, 720, srcSpan), track(640, 360, srcSpan)}
	if !renditionsCompleteFromTracks(entry, expected, maskedSource, srcSpan) {
		t.Fatal("expected a complete ladder without the masked source to pass")
	}
	// Without source names no track is provably a rendition: fail closed.
	unnamed := []processingMetaVideoTrack{src(1280, 720, 3000), src(1280, 720, srcSpan), src(640, 360, srcSpan)}
	if renditionsCompleteFromTracks(entry, expected, unnamed, srcSpan) {
		t.Fatal("expected tracks without source names to fail closed")
	}
}

func TestMistJSONURLUsesHTTPPortForAPIURL(t *testing.T) {
	got := mistJSONURL("http://mistserver:4242", "processing+abc", "metaeverywhere=1")
	want := "http://mistserver:8080/json_processing+abc.js?metaeverywhere=1&" + sidecarReadParam + "=" + sidecarReadMarker
	if got != want {
		t.Fatalf("mistJSONURL = %q, want %q", got, want)
	}
}

func TestBootMistStreamRequestsJSONEndpoint(t *testing.T) {
	var gotPath string
	var gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"meta":{"tracks":{}}}`))
	}))
	t.Cleanup(server.Close)

	h := &ProcessingJobHandler{mistServerURL: server.URL}
	if err := h.bootMistStream("processing+artifact123"); err != nil {
		t.Fatalf("bootMistStream failed: %v", err)
	}
	if gotPath != "/json_processing+artifact123.js" {
		t.Fatalf("path = %q, want json endpoint", gotPath)
	}
	if gotQuery != "metaeverywhere=1&inclzero=1&"+sidecarReadParam+"="+sidecarReadMarker {
		t.Fatalf("query = %q, want meta query with Helmsman's read marker", gotQuery)
	}
}

func TestGenerateDTSHFetchesJSONEndpoint(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"meta":{"tracks":{}}}`))
	}))
	t.Cleanup(server.Close)

	if err := GenerateDTSH(server.URL, "vod+artifact123", "", logrus.NewEntry(logrus.New())); err != nil {
		t.Fatalf("GenerateDTSH failed: %v", err)
	}
	if gotPath != "/json_vod+artifact123.js" {
		t.Fatalf("path = %q, want DTSH json endpoint", gotPath)
	}
}

func shortenDTSHHeaderWindow(t *testing.T, window time.Duration) {
	t.Helper()
	prevWindow, prevPoll := dtshHeaderWindow, dtshPollInterval
	dtshHeaderWindow, dtshPollInterval = window, 10*time.Millisecond
	t.Cleanup(func() { dtshHeaderWindow, dtshPollInterval = prevWindow, prevPoll })
}

// The input keeps building the header after its boot request answers "not
// ready"; booting again inside that time starts a second input. One boot is
// sent, and the sidecar landing later is the success signal.
func TestGenerateDTSHForPathBootsOnceWhileHeaderBuilds(t *testing.T) {
	shortenDTSHHeaderWindow(t, 5*time.Second)
	dtshPath := filepath.Join(t.TempDir(), "artifact.mkv.dtsh")
	var boots atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if boots.Add(1) == 1 {
			go func() {
				time.Sleep(2500 * time.Millisecond)
				_ = os.WriteFile(dtshPath, validDTSHBytes(), 0o644)
			}()
		}
		_, _ = w.Write([]byte(`{"error":"Stream is booting"}`))
	}))
	t.Cleanup(server.Close)

	if err := GenerateDTSHForPath(server.URL, "vod+bootonce", dtshPath, logrus.NewEntry(logrus.New())); err != nil {
		t.Fatalf("GenerateDTSHForPath failed: %v", err)
	}
	if got := boots.Load(); got != 1 {
		t.Fatalf("stream booted %d times while its header was building, want 1", got)
	}
}

// Concurrent requests for one stream (inline finalize, background retry,
// Foghorn's re-request) share one generation and one boot.
func TestGenerateDTSHForPathSharesConcurrentGenerations(t *testing.T) {
	shortenDTSHHeaderWindow(t, 5*time.Second)
	dtshPath := filepath.Join(t.TempDir(), "artifact.mkv.dtsh")
	var boots atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		boots.Add(1)
		<-release
		_ = os.WriteFile(dtshPath, validDTSHBytes(), 0o644)
		_, _ = w.Write([]byte(`{"meta":{"tracks":{}}}`))
	}))
	t.Cleanup(server.Close)

	const callers = 4
	errs := make(chan error, callers)
	for range callers {
		go func() {
			errs <- GenerateDTSHForPath(server.URL, "vod+shared", dtshPath, logrus.NewEntry(logrus.New()))
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	for range callers {
		if err := <-errs; err != nil {
			t.Fatalf("GenerateDTSHForPath failed: %v", err)
		}
	}
	if got := boots.Load(); got != 1 {
		t.Fatalf("%d concurrent generations booted the stream %d times, want 1", callers, got)
	}
}

func TestGenerateDTSHForPathRequiresSidecarFile(t *testing.T) {
	shortenDTSHHeaderWindow(t, 500*time.Millisecond)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"meta":{"tracks":{}}}`))
	}))
	t.Cleanup(server.Close)

	dtshPath := filepath.Join(t.TempDir(), "artifact.mkv.dtsh")
	nullLogger, hook := logrustest.NewNullLogger()
	err := GenerateDTSHForPath(server.URL, "vod+artifact123", dtshPath, logrus.NewEntry(nullLogger))
	if err == nil {
		t.Fatal("expected missing sidecar to fail")
	}
	if !strings.Contains(err.Error(), "dtsh file not ready") {
		t.Fatalf("error = %v, want dtsh readiness error", err)
	}
	// The json endpoint answering must not be reported as a generated sidecar.
	var warned bool
	for _, entry := range hook.AllEntries() {
		if entry.Level <= logrus.InfoLevel && strings.Contains(entry.Message, "completed") {
			t.Fatalf("success logged although no sidecar landed: %q", entry.Message)
		}
		if entry.Level == logrus.WarnLevel && strings.Contains(entry.Message, "no valid sidecar landed") {
			warned = true
		}
	}
	if !warned {
		t.Fatal("expected a warning that the sidecar never landed")
	}
}

func TestGenerateDTSHForPathWaitsForSidecarFile(t *testing.T) {
	dir := t.TempDir()
	dtshPath := filepath.Join(dir, "artifact.mkv.dtsh")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = os.WriteFile(dtshPath, validDTSHBytes(), 0o644)
		}()
		_, _ = w.Write([]byte(`{"meta":{"tracks":{}}}`))
	}))
	t.Cleanup(server.Close)

	if err := GenerateDTSHForPath(server.URL, "vod+artifact123", dtshPath, logrus.NewEntry(logrus.New())); err != nil {
		t.Fatalf("GenerateDTSHForPath failed: %v", err)
	}
}

func TestGenerateDTSHForPathRejectsEmptyTrackSidecar(t *testing.T) {
	shortenDTSHHeaderWindow(t, 500*time.Millisecond)
	dir := t.TempDir()
	dtshPath := filepath.Join(dir, "artifact.mkv.dtsh")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = os.WriteFile(dtshPath, emptyTrackDTSHBytes(), 0o644)
		}()
		_, _ = w.Write([]byte(`{"meta":{"tracks":{}}}`))
	}))
	t.Cleanup(server.Close)

	err := GenerateDTSHForPath(server.URL, "vod+artifact123", dtshPath, logrus.NewEntry(logrus.New()))
	if err == nil {
		t.Fatal("expected invalid sidecar to fail")
	}
	if !strings.Contains(err.Error(), "dtsh file invalid") {
		t.Fatalf("error = %v, want invalid dtsh error", err)
	}
}

func TestProcessingMuxTargetURISelectsAllTracks(t *testing.T) {
	got := processingMuxTargetURI("/var/lib/mistserver/recordings/vod/hash.mkv")
	want := "/var/lib/mistserver/recordings/vod/hash.mkv?audio=all&video=all&meta=all&subtitle=all"
	if got != want {
		t.Fatalf("target URI = %q, want %q", got, want)
	}
}

func TestProcessingMuxTargetURIWithVideoSelector(t *testing.T) {
	got := processingMuxTargetURIWithVideo("/var/lib/mistserver/recordings/vod/hash.mkv", "i7,i8")
	want := "/var/lib/mistserver/recordings/vod/hash.mkv?audio=all&video=i7,i8&meta=all&subtitle=all"
	if got != want {
		t.Fatalf("target URI = %q, want %q", got, want)
	}
}

func TestProcessingMuxTargetURIWithThumbnailSelectors(t *testing.T) {
	got := processingMuxTargetURIWithSelectors("/var/lib/mistserver/recordings/clips/hash.mkv", "i7,JPEG", "all,thumbvtt")
	want := "/var/lib/mistserver/recordings/clips/hash.mkv?audio=all&video=i7,JPEG&meta=all,thumbvtt&subtitle=all"
	if got != want {
		t.Fatalf("target URI = %q, want %q", got, want)
	}
}

func TestChooseProcessingVideoSelectorSelectsCompleteRenditions(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	entry := logrus.NewEntry(log)
	processes := `[{"process":"Livepeer","target_profiles":[{"name":"720p","height":720},{"name":"360p","height":360}]}]`
	source := mist.SourceMediaInfo{Width: 1920, Height: 1080}
	tracks := []processingMetaVideoTrack{
		chapterTrack(1, 1920, 1080, 30000),
		renditionTrack(2, 1280, 720, 30000),
		renditionTrack(3, 640, 360, 30000),
	}
	got := chooseProcessingVideoSelector(entry, processes, tracks, source, 30000, nil)
	if got != "i2,i3" {
		t.Fatalf("selector = %q, want rendition tracks", got)
	}
}

func TestAppendAuxiliaryVideoSelectorsRequestsCurrentJPEGTracks(t *testing.T) {
	if got := appendAuxiliaryVideoSelectors("i1", false); got != "i1" {
		t.Fatalf("selector = %q, want playable source only", got)
	}
	if got := appendAuxiliaryVideoSelectors("i1", true); got != "i1,JPEG" {
		t.Fatalf("selector = %q, want playable source plus current JPEG tracks", got)
	}
	if got := appendAuxiliaryVideoSelectors("all", true); got != "all" {
		t.Fatalf("all selector = %q, want all", got)
	}
}

func TestChooseProcessingVideoSelectorFallsBackToSourceWhenRenditionIncomplete(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	entry := logrus.NewEntry(log)
	processes := `[{"process":"Livepeer","target_profiles":[{"name":"720p","height":720},{"name":"360p","height":360}]}]`
	source := mist.SourceMediaInfo{Width: 1920, Height: 1080}
	tracks := []processingMetaVideoTrack{
		chapterTrack(1, 1920, 1080, 30000),
		renditionTrack(2, 1280, 720, 30000),
		renditionTrack(3, 640, 360, 1000),
	}
	got := chooseProcessingVideoSelector(entry, processes, tracks, source, 30000, nil)
	if got != "i1" {
		t.Fatalf("selector = %q, want source track", got)
	}
}

func TestChooseProcessingVideoSelectorSameHeightSourceAndRendition(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	entry := logrus.NewEntry(log)
	processes := `[{"process":"Livepeer","target_profiles":[{"name":"720p","height":720},{"name":"360p","height":360}]}]`
	source := mist.SourceMediaInfo{Width: 1280, Height: 720}
	tracks := []processingMetaVideoTrack{
		chapterTrack(9, 1280, 720, 30000),
		chapterTrack(1, 1280, 720, 30000),
		chapterTrack(3, 640, 360, 30000),
	}
	tracks[0].source = "video_1"
	tracks[2].source = "video_1"
	got := chooseProcessingVideoSelector(entry, processes, tracks, source, 30000, nil)
	if got != "i9,i3" {
		t.Fatalf("selector = %q, want same-height rendition plus 360p", got)
	}
}

func chapterTrack(id int64, width, height int, span float64) processingMetaVideoTrack {
	return processingMetaVideoTrack{
		codec:      "H264",
		width:      width,
		height:     height,
		firstms:    0,
		lastms:     span,
		trackID:    id,
		hasTrackID: true,
	}
}

// renditionTrack is a process output as Mist reports it on a processing
// stream: it names the track it was derived from.
func renditionTrack(id int64, width, height int, span float64) processingMetaVideoTrack {
	t := chapterTrack(id, width, height, span)
	t.source = "video_H264_1920x1080_30fps_0"
	return t
}

// Source-only material (a clip cut from an untranscoded stream): renditions are
// requested but only the source track exists, so the selector publishes source.
func TestChooseProcessingVideoSelectorSourceOnlyMaterial(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	entry := logrus.NewEntry(log)
	processes := `[{"process":"Livepeer","target_profiles":[{"name":"720p","height":720}]}]`
	source := mist.SourceMediaInfo{Width: 1920, Height: 1080}
	tracks := []processingMetaVideoTrack{chapterTrack(1, 1920, 1080, 30000)}
	got := chooseProcessingVideoSelector(entry, processes, tracks, source, 30000, nil)
	if got != "i1" {
		t.Fatalf("selector = %q, want source track", got)
	}
}

func TestClipRequestedSpanMs(t *testing.T) {
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_start_unix": "1000",
		"source_stop_unix":  "1030",
	}}
	if got := clipRequestedSpanMs(req); got != 30000 {
		t.Fatalf("span = %v, want 30000", got)
	}
	if got := clipRequestedSpanMs(&ipcpb.ProcessingJobRequest{}); got != 0 {
		t.Fatalf("empty span = %v, want 0", got)
	}
	inverted := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_start_unix": "1030",
		"source_stop_unix":  "1000",
	}}
	if got := clipRequestedSpanMs(inverted); got != 0 {
		t.Fatalf("inverted span = %v, want 0", got)
	}
}

func TestHasPendingJob(t *testing.T) {
	stream := "processing+test_pending_" + t.Name()

	pendingJobsMu.Lock()
	pendingJobs[stream] = make(chan ProcessingPushEndEvent, 1)
	pendingJobsMu.Unlock()

	if !HasPendingJob(stream) {
		t.Fatal("expected true after registering channel")
	}

	pendingJobsMu.Lock()
	delete(pendingJobs, stream)
	pendingJobsMu.Unlock()

	if HasPendingJob(stream) {
		t.Fatal("expected false after cleanup")
	}
}

func TestSignalProcessingComplete(t *testing.T) {
	stream := "processing+test_signal_" + t.Name()

	ch := make(chan ProcessingPushEndEvent, 1)
	pendingJobsMu.Lock()
	pendingJobs[stream] = ch
	pendingJobsMu.Unlock()

	defer func() {
		pendingJobsMu.Lock()
		delete(pendingJobs, stream)
		pendingJobsMu.Unlock()
	}()

	SignalProcessingComplete(stream)

	select {
	case evt := <-ch:
		if evt.PushStatus != "0" {
			t.Fatalf("PushStatus = %q, want clean status", evt.PushStatus)
		}
	case <-time.After(time.Second):
		t.Fatal("expected signal on registered channel")
	}

	// Signaling an unregistered stream must not panic
	SignalProcessingComplete("processing+nonexistent_stream")
}

func TestProcessingPushFailureMessageIncludesMistDetails(t *testing.T) {
	evt := ProcessingPushEndEvent{
		StreamName:  "processing+artifact",
		PushStatus:  "7",
		LogMessages: "Sink thread failed",
	}
	got := processingPushFailureMessage(evt)
	if !strings.Contains(got, "status=7") || !strings.Contains(got, "Sink thread failed") {
		t.Fatalf("failure message missing details: %q", got)
	}
	if processingPushSucceeded(evt) {
		t.Fatal("expected non-zero push status to fail")
	}
}

func TestProcessingPushStatusJSONIsInformational(t *testing.T) {
	evt := ProcessingPushEndEvent{
		StreamName: "processing+artifact",
		PushStatus: `{"active_ms":4928,"bytes":20810580,"current_target":"/var/lib/mistserver/recordings/vod/artifact.mkv","tracks":[1]}`,
	}
	if !processingPushSucceeded(evt) {
		t.Fatal("expected Mist PUSH_END status JSON to be treated as successful termination")
	}
}

func TestSignalProcessingRecordingEnd(t *testing.T) {
	stream := "processing+test_recording_" + t.Name()
	ch := registerProcessingRecordingEndListener(stream)
	defer unregisterProcessingRecordingEndListener(stream)

	SignalProcessingRecordingEnd(ProcessingRecordingEndEvent{
		StreamName:      stream,
		FilePath:        "/tmp/output.mkv",
		BytesWritten:    12,
		MediaDurationMs: 30,
	})

	select {
	case evt := <-ch:
		if evt.FilePath != "/tmp/output.mkv" || evt.BytesWritten != 12 {
			t.Fatalf("recording event = %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("expected recording end signal on registered channel")
	}

	SignalProcessingRecordingEnd(ProcessingRecordingEndEvent{StreamName: "processing+missing"})
}

func TestValidateProcessingRecordingEnd(t *testing.T) {
	outputPath := filepath.Join(t.TempDir(), "artifact.mkv")
	videoTrack := []*ipcpb.StreamTrack{{TrackType: "video", Codec: "H264"}}
	if err := validateProcessingRecordingEnd(ProcessingRecordingEndEvent{
		FilePath:        outputPath,
		BytesWritten:    1024,
		MediaDurationMs: 1000,
		ExitReason:      "CLEAN_EOF",
		FullTracks:      videoTrack,
	}, outputPath); err != nil {
		t.Fatalf("expected valid recording end: %v", err)
	}
	if err := validateProcessingRecordingEnd(ProcessingRecordingEndEvent{
		FilePath:        outputPath,
		BytesWritten:    1024,
		MediaDurationMs: 1000,
		ExitReason:      "CLEAN_EOF",
	}, outputPath); err == nil {
		t.Fatal("expected a recording that selected no tracks to fail")
	}
	if err := validateProcessingRecordingEnd(ProcessingRecordingEndEvent{
		FilePath:        outputPath,
		BytesWritten:    1024,
		MediaDurationMs: 1000,
		ExitReason:      "WRITE_FAILURE",
		HumanExitReason: "disk full",
	}, outputPath); err == nil {
		t.Fatal("expected non-clean exit reason to fail despite positive bytes/duration")
	}
	if err := validateProcessingRecordingEnd(ProcessingRecordingEndEvent{
		FilePath:        outputPath,
		BytesWritten:    1024,
		MediaDurationMs: 1000,
	}, outputPath); err == nil {
		t.Fatal("expected missing exit reason to fail")
	}
	if err := validateProcessingRecordingEnd(ProcessingRecordingEndEvent{
		FilePath:        outputPath,
		BytesWritten:    0,
		MediaDurationMs: 1000,
		ExitReason:      "CLEAN_EOF",
	}, outputPath); err == nil {
		t.Fatal("expected zero-byte recording to fail")
	}
	if err := validateProcessingRecordingEnd(ProcessingRecordingEndEvent{
		FilePath:        outputPath,
		BytesWritten:    1024,
		MediaDurationMs: 0,
		ExitReason:      "CLEAN_EOF",
	}, outputPath); err == nil {
		t.Fatal("expected zero-duration recording to fail")
	}
}

func TestBuildLocalProcessingSourceURL_DefaultsToMKV(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://mistserver:4242/api2"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":        "live",
		"source_stream_name": "live+stream-1",
		"source_start_unix":  "100",
		"source_stop_unix":   "130",
	}}

	got := h.buildLocalProcessingSourceURL(req)

	if !strings.HasPrefix(got, "http://mistserver:8080/live+stream-1.mkv?") {
		t.Fatalf("source URL = %q, want local Mist MKV clipping URL", got)
	}
	if !strings.Contains(got, "duration=30") {
		t.Fatalf("source URL = %q, want duration query", got)
	}
	for _, want := range []string{"audio=all", "video=all%2C%21JPEG", "meta=all%2C%21thumbvtt", "subtitle=all", "rate=0"} {
		if !strings.Contains(got, want) {
			t.Fatalf("source URL = %q, want %s query", got, want)
		}
	}
	if strings.Contains(got, "token=") {
		t.Fatalf("source URL = %q, must carry no credential when the job has none", got)
	}
}

// A chapter is cut by media position from the chapter's recorded media start,
// so a chapter MKV whose DateUTC is its finalize time still yields the
// requested range instead of a cut Mist places outside the chapter.
func TestBuildLocalProcessingSourceURL_ChapterCutsByMediaPosition(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://mistserver:4242/api2"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":                   "chapter",
		"source_stream_name":            "vod+chapter-1",
		"source_start_unix":             "1797174826",
		"source_stop_unix":              "1797174832",
		"source_chapter_media_start_ms": "1797174818701",
	}}

	u, err := url.Parse(h.buildLocalProcessingSourceURL(req))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("start") != "7299" || q.Get("stop") != "13299" {
		t.Fatalf("source URL %q, want start=7299 stop=13299 in the chapter's media timeline", u)
	}
	if q.Has("startunix") || q.Has("stopunix") {
		t.Fatalf("source URL %q must not place the chapter cut by the MKV's wall clock", u)
	}
}

// A requested start before the chapter's first media is outside the chapter:
// the job fails instead of Mist clamping the cut to the chapter start.
func TestBuildLocalProcessingSourceURL_ChapterRangeBeforeMediaStartFails(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://mistserver:4242/api2"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":                   "chapter",
		"source_stream_name":            "vod+chapter-1",
		"source_start_unix":             "1797174818",
		"source_stop_unix":              "1797174828",
		"source_chapter_media_start_ms": "1797174818701",
	}}
	if got := h.buildLocalProcessingSourceURL(req); got != "" {
		t.Fatalf("source URL = %q, want none for a range starting before the chapter", got)
	}
}

// A chapter job without a recorded media start keeps the unix-time cut.
func TestBuildLocalProcessingSourceURL_ChapterWithoutMediaStartCutsByUnixTime(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://mistserver:4242/api2"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":        "chapter",
		"source_stream_name": "vod+chapter-1",
		"source_start_unix":  "1797174826",
		"source_stop_unix":   "1797174832",
	}}
	u, err := url.Parse(h.buildLocalProcessingSourceURL(req))
	if err != nil {
		t.Fatal(err)
	}
	if q := u.Query(); q.Get("startunix") != "1797174826" || q.Get("stopunix") != "1797174832" || q.Has("start") {
		t.Fatalf("source URL %q, want the unix-time cut", u)
	}
}

// A remote source node's Mist HTTP listens only on that node's loopback; the
// read goes to the node's public playback base, whose Caddy serves TLS on 443
// and routes /view to Mist.
func TestBuildLocalProcessingSourceURL_RemoteSourceReadsThroughThePublicBase(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://localhost:4242"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":        "live",
		"source_stream_name": "live+stream-1",
		"source_start_unix":  "100",
		"source_stop_unix":   "130",
		"source_base_url":    "https://edge-a.media.example.com/view",
	}}

	got := h.buildLocalProcessingSourceURL(req)

	if !strings.HasPrefix(got, "https://edge-a.media.example.com/view/live+stream-1.mkv?") {
		t.Fatalf("source URL = %q, want the source node's public /view base over TLS", got)
	}
}

func TestBuildLocalProcessingSourceURL_CarriesProcessingSourceCredential(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://mistserver:4242/api2"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":        "live",
		"source_stream_name": "live+stream-1",
		"source_start_unix":  "100",
		"source_stop_unix":   "130",
		"source_credential":  "fwproc.abc123.1800000000.c2ln",
	}}

	got := h.buildLocalProcessingSourceURL(req)

	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("token") != "fwproc.abc123.1800000000.c2ln" || len(u.Query()["token"]) != 1 {
		t.Fatalf("source URL = %q, want the job's processing-source credential as its single token", got)
	}
}

// Mist accounts the HTTP read as a viewer session named by its tkn and repeats that token as
// USER_END's first field. The read's token must make that USER_END recognisable as a
// processing read once Mist's payload is parsed.
func TestBuildLocalProcessingSourceURL_NamesTheReadsMistSession(t *testing.T) {
	h := &ProcessingJobHandler{mistServerURL: "http://mistserver:4242/api2"}
	req := &ipcpb.ProcessingJobRequest{Params: map[string]string{
		"source_kind":        "vod",
		"source_stream_name": "vod+asset-1",
		"source_start_unix":  "0",
		"source_stop_unix":   "30",
	}}
	u, err := url.Parse(h.buildLocalProcessingSourceURL(req))
	if err != nil {
		t.Fatal(err)
	}
	token := u.Query().Get("tkn")
	if token == "" {
		t.Fatalf("source URL %q carries no Mist session token", u)
	}
	userEnd := token + "\nvod+asset-1\nMKV\n127.0.0.1\n30\n0\n1024\n\n\n\n\nmist-session-1"
	trigger, err := mist.ParseTriggerToProtobuf(mist.TriggerUserEnd, []byte(userEnd), "edge-1", logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	if !mist.IsProcessingReadDisconnect(trigger.GetViewerDisconnect()) {
		t.Fatalf("USER_END for the read (token %q) is not recognised as a processing read", token)
	}
}

func TestStageProcessingSourceDownloadsSourceClip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "10")
			return
		}
		_, _ = w.Write([]byte("clip-bytes"))
	}))
	t.Cleanup(server.Close)

	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	req := &ipcpb.ProcessingJobRequest{
		ArtifactHash: "cliphash",
		Params: map[string]string{
			"source_format": "mkv",
		},
	}

	path, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), req, server.URL)
	if err != nil {
		t.Fatalf("stageProcessingSource failed: %v", err)
	}

	if filepath.Base(path) != "cliphash.mkv" {
		t.Fatalf("staged path = %q, want cliphash.mkv", path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read staged file: %v", err)
	}
	if string(got) != "clip-bytes" {
		t.Fatalf("staged bytes = %q", got)
	}
}

func TestStageLiveProcessingSourceDoesNotProbeHead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			t.Error("live extraction must not open a HEAD reader")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = w.Write([]byte("finite-clip"))
	}))
	t.Cleanup(server.Close)
	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	req := &ipcpb.ProcessingJobRequest{ArtifactHash: "clip", Params: map[string]string{
		"source_kind": "live", "source_stream_name": "live+source", "source_start_unix": "100", "source_stop_unix": "110",
	}}
	path, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), req, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "finite-clip" {
		t.Fatalf("staged bytes %q: %v", got, err)
	}
}

func TestProcessingSourceFailureDoesNotLeakCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(server.Close)
	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	for _, credential := range []string{"token=fwproc.secret", "X-Amz-Signature=secret"} {
		req := &ipcpb.ProcessingJobRequest{ArtifactHash: "failed", Params: map[string]string{
			"source_kind": "live", "source_stream_name": "live+source",
		}}
		_, err := h.stageProcessingSource(logrus.NewEntry(logrus.New()), req, server.URL+"/?"+credential)
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), server.URL) {
			t.Fatalf("unsafe failure: %v", err)
		}
	}
}

func TestProcessingHeadProbeHasIndependentBudget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, ok := headContentLength(ctx, http.DefaultClient, server.URL); ok || ctx.Err() != nil {
		t.Fatalf("HEAD exhausted download budget: known=%v, context=%v", ok, ctx.Err())
	}
}

func TestProcessingOutputPath_ClipUsesStreamScopedClipDir(t *testing.T) {
	root := t.TempDir()
	h := &ProcessingJobHandler{storagePath: root}
	req := &ipcpb.ProcessingJobRequest{
		ArtifactHash: "cliphash",
		Params: map[string]string{
			"output_stream_name": "demo_live_stream_001",
		},
	}

	output, err := h.prepareProcessingOutput(discardLog(), req, true)
	if err != nil {
		t.Fatalf("prepareProcessingOutput returned error: %v", err)
	}

	wantDir := filepath.Join(root, "clips", "demo_live_stream_001")
	if output.servedDir != wantDir {
		t.Fatalf("dir = %q, want %q", output.servedDir, wantDir)
	}
	wantPath := filepath.Join(wantDir, "cliphash.mkv")
	if output.served != wantPath {
		t.Fatalf("path = %q, want %q", output.served, wantPath)
	}
	if filepath.Dir(output.staged) != filepath.Join(root, "processing") {
		t.Fatalf("staged = %q, want a file in the processing dir", output.staged)
	}
}

func TestProcessingOutputPath_ClipRequiresOutputStream(t *testing.T) {
	h := &ProcessingJobHandler{storagePath: t.TempDir()}
	req := &ipcpb.ProcessingJobRequest{ArtifactHash: "cliphash", Params: map[string]string{}}

	if _, err := h.prepareProcessingOutput(discardLog(), req, true); err == nil {
		t.Fatal("expected missing output_stream_name error")
	}
}

func TestShouldIgnoreProcessExitByBootCount(t *testing.T) {
	ignored := map[string]int{}

	if shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "Livepeer", BootCount: 1}, ignored) {
		t.Fatal("unexpected ignore before any generation is retired")
	}

	ignoreProcessExitThrough(ignored, "Livepeer", 3)

	if !shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "Livepeer", BootCount: 2}, ignored) {
		t.Fatal("expected older Livepeer boot count to be ignored")
	}
	if !shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "Livepeer", BootCount: 3}, ignored) {
		t.Fatal("expected retired Livepeer boot count to be ignored")
	}
	if shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "Livepeer", BootCount: 4}, ignored) {
		t.Fatal("expected newer Livepeer boot count to remain eligible")
	}
	if shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "AV", BootCount: 1}, ignored) {
		t.Fatal("expected other process types to remain eligible")
	}
}

func TestShouldIgnoreProcessExitWhenTypeRetiredWithoutBootCount(t *testing.T) {
	ignored := map[string]int{}
	ignoreProcessExitThrough(ignored, "Livepeer", 0)

	if !shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "Livepeer", BootCount: 99}, ignored) {
		t.Fatal("expected all retired Livepeer exits to be ignored")
	}
	if !shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "Livepeer"}, ignored) {
		t.Fatal("expected missing boot count to be ignored for retired Livepeer exits")
	}
	if shouldIgnoreProcessExit(ProcessExitEvent{ProcessType: "AV", BootCount: 1}, ignored) {
		t.Fatal("expected non-retired process types to remain eligible")
	}
}

func TestWaitForProcessingStreamReadyReturnsLivepeerFallbackOnBootExit(t *testing.T) {
	h := &ProcessingJobHandler{}
	req := &ipcpb.ProcessingJobRequest{
		ProcessesJson: `[{"process":"Livepeer","source_track":"maxbps","track_select":"video=maxbps"}]`,
	}
	processExitCh := make(chan ProcessExitEvent, 1)
	processExitCh <- ProcessExitEvent{
		StreamName:  "processing+artifact",
		ProcessType: "Livepeer",
		ExitCode:    2,
		BootCount:   1,
		Status:      "unrecoverable",
		Reason:      "too many upload failures",
	}

	_, _, err := h.waitForProcessingStreamReady(context.Background(), logrus.NewEntry(logrus.New()), nil, req, "processing+artifact", req.GetProcessesJson(), processExitCh, nil, nil, map[string]int{})
	var fallbackErr *livepeerReadinessFallbackError
	if !errors.As(err, &fallbackErr) {
		t.Fatalf("expected livepeer readiness fallback error, got %v", err)
	}
	if fallbackErr.evt.Reason != "too many upload failures" {
		t.Fatalf("fallback reason = %q", fallbackErr.evt.Reason)
	}
}

func TestNextProcessExitEventSkipsRetiredGenerations(t *testing.T) {
	ignored := map[string]int{}
	ignoreProcessExitThrough(ignored, "Livepeer", 2)
	processExitCh := make(chan ProcessExitEvent, 2)
	processExitCh <- ProcessExitEvent{ProcessType: "Livepeer", BootCount: 2, Status: "unrecoverable"}
	processExitCh <- ProcessExitEvent{ProcessType: "Livepeer", BootCount: 3, Status: "unrecoverable"}

	evt, ok := nextProcessExitEvent(processExitCh, ignored)
	if !ok {
		t.Fatal("expected eligible process exit event")
	}
	if evt.BootCount != 3 {
		t.Fatalf("boot count = %d, want 3", evt.BootCount)
	}
}

func TestProcessSegmentCompleteListenersRouteByStream(t *testing.T) {
	avCh := RegisterProcessAVSegmentCompleteListener("processing+target")
	defer UnregisterProcessAVSegmentCompleteListener("processing+target")
	lpCh := RegisterLivepeerSegmentCompleteListener("processing+target")
	defer UnregisterLivepeerSegmentCompleteListener("processing+target")

	RouteProcessAVSegmentComplete(ProcessAVSegmentCompleteEvent{StreamName: "processing+other", IsFinal: true})
	RouteLivepeerSegmentComplete(LivepeerSegmentCompleteEvent{StreamName: "processing+other", RenditionCount: 4})
	if _, ok := nextProcessAVSegmentCompleteEvent(avCh); ok {
		t.Fatal("unexpected AV event for different stream")
	}
	if _, ok := nextLivepeerSegmentCompleteEvent(lpCh); ok {
		t.Fatal("unexpected Livepeer event for different stream")
	}

	RouteProcessAVSegmentComplete(ProcessAVSegmentCompleteEvent{StreamName: "processing+target", IsFinal: true})
	RouteLivepeerSegmentComplete(LivepeerSegmentCompleteEvent{StreamName: "processing+target", RenditionCount: 4})
	if _, ok := nextProcessAVSegmentCompleteEvent(avCh); !ok {
		t.Fatal("expected AV event for target stream")
	}
	if _, ok := nextLivepeerSegmentCompleteEvent(lpCh); !ok {
		t.Fatal("expected Livepeer event for target stream")
	}
}

func TestWaitForProcessingOutput_SucceedsWhenFileExists(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "out.mkv")
	if err := os.WriteFile(outputPath, []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}

	size, err := waitForProcessingOutput(outputPath, time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 2 {
		t.Fatalf("expected size 2, got %d", size)
	}
}

func TestWaitForProcessingOutput_WaitsForDelayedFile(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "delayed.mkv")

	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile(outputPath, []byte("ready"), 0644)
	}()

	size, err := waitForProcessingOutput(outputPath, time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 5 {
		t.Fatalf("expected size 5, got %d", size)
	}
}

func TestWaitForProcessingOutput_FailsForEmptyFile(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "empty.mkv")
	if err := os.WriteFile(outputPath, nil, 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := waitForProcessingOutput(outputPath, 150*time.Millisecond); err == nil {
		t.Fatal("expected validation error for empty file")
	}
}

// recordingEndPredatesPush must reject only events from a push that started
// before the current attempt. Mist derives time_started from two truncated
// clocks, so the live push can report one second before the captured push-start
// (seen on the stack: 1790346823 against 1790346824, which stalled a clip at 0%).
func TestRecordingEndPredatesPush(t *testing.T) {
	const pushStartedAt int64 = 1000
	cases := []struct {
		name        string
		timeStarted int64
		pushStarted int64
		wantStale   bool
	}{
		{"two seconds earlier is stale", pushStartedAt - 2, pushStartedAt, true},
		{"one second earlier is live (Mist rounding)", pushStartedAt - 1, pushStartedAt, false},
		{"same second is live", pushStartedAt, pushStartedAt, false},
		{"later is live", pushStartedAt + 1, pushStartedAt, false},
		{"zero timestamp is never stale", 0, pushStartedAt, false},
		{"no push baseline is never stale", 500, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recordingEndPredatesPush(tc.timeStarted, tc.pushStarted); got != tc.wantStale {
				t.Fatalf("recordingEndPredatesPush(%d, %d) = %v, want %v",
					tc.timeStarted, tc.pushStarted, got, tc.wantStale)
			}
		})
	}
}

// A stale RECORDING_END from a retired push must not starve the restarted push's
// authoritative event. With a single-slot listener the stale event fills the
// channel and the non-blocking send drops the real one; the buffered listener
// plus the predicate filter must surface the live event instead of timing out.
func TestProcessingRecordingEnd_StaleThenCurrentDelivery(t *testing.T) {
	const streamName = "processing+stale-then-current"
	ch := registerProcessingRecordingEndListener(streamName)
	defer unregisterProcessingRecordingEndListener(streamName)

	const pushStartedAt int64 = 2000
	// Retired push (started before the current attempt) lands first.
	SignalProcessingRecordingEnd(ProcessingRecordingEndEvent{
		StreamName:   streamName,
		TimeStarted:  pushStartedAt - 5,
		BytesWritten: 1,
	})
	// The restarted push's authoritative completion event.
	SignalProcessingRecordingEnd(ProcessingRecordingEndEvent{
		StreamName:   streamName,
		TimeStarted:  pushStartedAt,
		BytesWritten: 999,
	})

	var got *ProcessingRecordingEndEvent
	for got == nil {
		select {
		case evt := <-ch:
			if recordingEndPredatesPush(evt.TimeStarted, pushStartedAt) {
				continue
			}
			e := evt
			got = &e
		case <-time.After(time.Second):
			t.Fatal("live RECORDING_END was dropped (channel starvation)")
		}
	}
	if got.BytesWritten != 999 {
		t.Fatalf("expected live event (bytes=999), got bytes=%d", got.BytesWritten)
	}
}

func TestDrainProcessingGenerationWaitsUntilStreamDisappears(t *testing.T) {
	const streamName = "processing+drain"
	calls := 0
	err := drainProcessingGenerationFromActiveStreams(logrus.NewEntry(logrus.New()), streamName, func() (map[string]interface{}, error) {
		calls++
		switch calls {
		case 1:
			return nil, errors.New("mist api temporarily unavailable")
		case 2:
			return map[string]interface{}{
				"active_streams": map[string]interface{}{
					streamName: map[string]interface{}{"outputs": float64(1)},
				},
			}, nil
		default:
			return map[string]interface{}{
				"active_streams": map[string]interface{}{},
			}, nil
		}
	}, 100*time.Millisecond, time.Millisecond)
	if err != nil {
		t.Fatalf("drain returned error: %v", err)
	}
	if calls < 3 {
		t.Fatalf("drain stopped after %d calls, want at least 3", calls)
	}
}

type fakeProcessingRuntimeClient struct {
	calls  []string
	pushes []mist.PushInfo
}

func (f *fakeProcessingRuntimeClient) PushList() ([]mist.PushInfo, error) {
	f.calls = append(f.calls, "push_list")
	return f.pushes, nil
}

func (f *fakeProcessingRuntimeClient) PushKill(pushID int) error {
	f.calls = append(f.calls, "push_kill:"+strconv.Itoa(pushID))
	return nil
}

func (f *fakeProcessingRuntimeClient) NukeStream(name string) error {
	f.calls = append(f.calls, "nuke_stream:"+name)
	return nil
}

func (f *fakeProcessingRuntimeClient) StopSessions(streamName string) error {
	f.calls = append(f.calls, "stop_sessions:"+streamName)
	return nil
}

func (f *fakeProcessingRuntimeClient) GetActiveStreams() (map[string]interface{}, error) {
	f.calls = append(f.calls, "active_streams")
	return map[string]interface{}{"active_streams": map[string]interface{}{}}, nil
}

func TestRestartProcessingStreamForLocalFallbackStopsSessionsBeforeDrain(t *testing.T) {
	isolateProcessingOverrideState(t)
	const streamName = "processing+fallback"
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "out.mkv")
	if err := os.WriteFile(outputPath, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeProcessingRuntimeClient{
		pushes: []mist.PushInfo{{ID: 7, StreamName: streamName}},
	}
	h := NewProcessingJobHandler(logrus.New(), "", dir, dir)

	if err := h.restartProcessingStreamForLocalFallback(logrus.NewEntry(logrus.New()), client, streamName, outputPath, 99); err != nil {
		t.Fatalf("restartProcessingStreamForLocalFallback returned error: %v", err)
	}
	if _, err := os.Stat(outputPath); !os.IsNotExist(err) {
		t.Fatalf("retired output still exists or stat failed with %v", err)
	}

	want := strings.Join([]string{
		"push_kill:99",
		"stop_sessions:" + streamName,
		"nuke_stream:" + streamName,
		"stop_sessions:" + streamName,
		"active_streams",
	}, ",")
	if got := strings.Join(client.calls, ","); got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
}

func TestRestartProcessingStreamForLocalFallbackFallsBackToStreamLookupWhenPushIDMissing(t *testing.T) {
	isolateProcessingOverrideState(t)
	const streamName = "processing+fallback"
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "out.mkv")
	if err := os.WriteFile(outputPath, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeProcessingRuntimeClient{
		pushes: []mist.PushInfo{
			{ID: 6, StreamName: streamName, TargetURI: "/tmp/other.mkv"},
			{ID: 7, StreamName: streamName, TargetURI: processingMuxTargetURI(outputPath)},
		},
	}
	h := NewProcessingJobHandler(logrus.New(), "", dir, dir)

	if err := h.restartProcessingStreamForLocalFallback(logrus.NewEntry(logrus.New()), client, streamName, outputPath, 0); err != nil {
		t.Fatalf("restartProcessingStreamForLocalFallback returned error: %v", err)
	}

	wantPrefix := strings.Join([]string{
		"push_list",
		"push_kill:7",
	}, ",")
	if got := strings.Join(client.calls[:2], ","); got != wantPrefix {
		t.Fatalf("first calls = %s, want %s", got, wantPrefix)
	}
}

func TestFindProcessingPushIDMatchesStreamAndTarget(t *testing.T) {
	const streamName = "processing+find"
	const targetURI = "/tmp/out.mkv?audio=all&video=all&meta=all&subtitle=all"
	client := &fakeProcessingRuntimeClient{
		pushes: []mist.PushInfo{
			{ID: 3, StreamName: streamName, TargetURI: "/tmp/other.mkv"},
			{ID: 4, StreamName: "processing+other", TargetURI: targetURI},
			{ID: 5, StreamName: streamName, TargetURI: targetURI},
		},
	}

	got := findProcessingPushID(logrus.NewEntry(logrus.New()), client, streamName, targetURI)
	if got != 5 {
		t.Fatalf("push id = %d, want 5", got)
	}
}

func TestDrainProcessingGenerationFailsWhenStreamStaysActive(t *testing.T) {
	const streamName = "processing+stuck"
	err := drainProcessingGenerationFromActiveStreams(logrus.NewEntry(logrus.New()), streamName, func() (map[string]interface{}, error) {
		return map[string]interface{}{
			"active_streams": map[string]interface{}{
				streamName: map[string]interface{}{"outputs": float64(1)},
			},
		}, nil
	}, 5*time.Millisecond, time.Millisecond)
	if err == nil {
		t.Fatal("expected stuck stream to fail drain")
	}
	if !strings.Contains(err.Error(), "still active after drain deadline") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func validDTSHBytes() []byte {
	return dtscHeaderPacket(packedObject(
		packedMember("version", packedInt(1)),
		packedMember("tracks", packedObject(
			packedMember("1", packedObject(
				packedMember("type", packedString("video")),
			)),
		)),
	))
}

func emptyTrackDTSHBytes() []byte {
	return dtscHeaderPacket(packedObject(
		packedMember("version", packedInt(1)),
		packedMember("tracks", packedObject()),
	))
}

func dtscHeaderPacket(payload []byte) []byte {
	out := make([]byte, 8, len(payload)+8)
	copy(out, "DTSC")
	binary.BigEndian.PutUint32(out[4:8], uint32(len(payload)))
	return append(out, payload...)
}

func packedObject(members ...[]byte) []byte {
	out := []byte{0xe0}
	for _, member := range members {
		out = append(out, member...)
	}
	return append(out, 0x00, 0x00, 0xee)
}

func packedMember(name string, value []byte) []byte {
	out := make([]byte, 2, len(name)+len(value)+2)
	binary.BigEndian.PutUint16(out, uint16(len(name)))
	out = append(out, []byte(name)...)
	return append(out, value...)
}

func packedInt(v uint64) []byte {
	out := make([]byte, 9)
	out[0] = 0x01
	binary.BigEndian.PutUint64(out[1:], v)
	return out
}

func packedString(v string) []byte {
	out := make([]byte, 5, len(v)+5)
	out[0] = 0x02
	binary.BigEndian.PutUint32(out[1:], uint32(len(v)))
	return append(out, []byte(v)...)
}

func TestExtractActiveStreamMetadataPrefersSourceTracks(t *testing.T) {
	got := extractActiveStreamMetadata(map[string]interface{}{
		"health": map[string]interface{}{
			"audio_AAC_2ch_44100hz_1": map[string]interface{}{
				"codec": "AAC", "channels": float64(2), "rate": float64(44100), "idx": float64(1),
			},
			"audio_opus_2ch_48000hz_3": map[string]interface{}{
				"codec": "opus", "channels": float64(2), "rate": float64(48000), "idx": float64(3), "source": "1",
			},
			"video_H264_1920x1080_0": map[string]interface{}{
				"codec": "H264", "width": float64(1920), "height": float64(1080), "idx": float64(0),
			},
			"video_H264_1280x720_2": map[string]interface{}{
				"codec": "H264", "width": float64(1280), "height": float64(720), "idx": float64(2), "source": "0",
			},
			"video_JPEG_1600x900_4": map[string]interface{}{
				"codec": "JPEG", "width": float64(1600), "height": float64(2160), "idx": float64(4),
			},
		},
	})
	want := map[string]string{
		"video_codec": "H264", "resolution": "1920x1080", "width": "1920", "height": "1080",
		"audio_codec": "AAC", "audio_channels": "2", "audio_sample_rate": "44100",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

// R18-4 (staging rc18): a live clip's staged cut holds the 1080p source and a
// 1080p rendition; the staged file carries no lineage and the rendition spans
// longer. The ladder is incomplete, so the clip publishes source passthrough,
// which must be the source track recorded at cut time, not the rendition.
func TestClipSelectorPicksRecordedSourceOverLongerSameHeightRendition(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	entry := logrus.NewEntry(log)
	processes := `[{"process":"Livepeer","target_profiles":[{"name":"1080p","height":1080},{"name":"720p","height":720},{"name":"360p","height":360}]}]`
	source := mist.SourceMediaInfo{Width: 1920, Height: 1080}
	tracks := []processingMetaVideoTrack{
		chapterTrack(0, 1920, 1080, 20000),
		chapterTrack(9, 1920, 1080, 21370),
		chapterTrack(2, 1280, 720, 21370),
		chapterTrack(4, 640, 360, 1000),
	}
	got := chooseProcessingVideoSelector(entry, processes, tracks, source, 21370, map[int64]bool{0: true})
	if got != "i0" {
		t.Fatalf("selector = %q, want the recorded source track i0", got)
	}
}
