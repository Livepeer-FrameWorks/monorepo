package handlers

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// vodReport is a heartbeat of a viewer 40 seconds into a 10-minute video, with
// changes applied.
func vodReport(t *testing.T, changes map[string]any) string {
	t.Helper()
	report := map[string]any{
		"contentId": "demo", "sessionId": "sess-1", "contentType": "vod", "playerType": "hlsjs", "flushReason": "heartbeat",
		"playedMs": 30000, "bucketWidthS": 2, "assetDurationS": 600, "maxBucketReached": 20,
		"retentionBuckets": []int{5, 6, 20}, "retentionSecondsWatched": []float64{2, 1.5, 0.25},
	}
	maps.Copy(report, changes)
	body, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// sendSession returns what Bridge forwards of a session report, or nil when it
// drops the report, and the HTTP status.
func sendSession(t *testing.T, body string) (*ipcpb.PlaybackSessionQoe, int) {
	t.Helper()
	sink := &fakeSink{}
	resolver := &fakeResolver{stream: &commodorepb.ResolvePlaybackIDResponse{TenantId: "11111111-1111-1111-1111-111111111111"}}
	w := postSession(newTestSessionHandler(resolver, sink, true, nil), body)
	if len(sink.triggers) == 0 {
		return nil, w.Code
	}
	return sink.triggers[0].GetPlaybackSessionQoe(), w.Code
}

// The browser measures stalls with performance.now, which has fractions of a
// millisecond.
func TestPlaybackSessionAcceptsFractions(t *testing.T) {
	qoe, code := sendSession(t, vodReport(t, map[string]any{"rebufferMs": 1200.30000001, "seekWaitMs": 799.6, "bitrateBpsSeconds": 1.5000000004e8}))
	if qoe == nil || code != http.StatusNoContent {
		t.Fatalf("a report with a stall was refused with %d", code)
	}
	if qoe.GetRebufferMs() != 1200 || qoe.GetSeekWaitMs() != 800 || qoe.GetBitrateBpsSeconds() != 150000000 {
		t.Errorf("rebuffer %d, seek %d, bitrate %d", qoe.GetRebufferMs(), qoe.GetSeekWaitMs(), qoe.GetBitrateBpsSeconds())
	}
}

func TestPlaybackSessionDropsImpossibleValues(t *testing.T) {
	const day = 24 * 60 * 60 * 1000
	for field, values := range map[string][2]any{
		"playedMs":           {day, day + 1},
		"rebufferMs":         {day, uint64(math.MaxUint64)},
		"seekWaitMs":         {day, 1e300},
		"rebufferCount":      {10000, uint32(math.MaxUint32)},
		"framesDecoded":      {20000000, uint64(1) << 60},
		"framesDropped":      {20000000, uint64(1) << 60},
		"framesCorrupted":    {20000000, uint64(1) << 60},
		"bitrateBpsSeconds":  {1e12, 1e18},
		"abrUpswitchCount":   {10000, 1 << 30},
		"abrDownswitchCount": {10000, 1 << 30},
		"liveEdgeLatencyMs":  {day, uint32(math.MaxUint32)},
	} {
		if qoe, code := sendSession(t, vodReport(t, map[string]any{field: values[0]})); qoe == nil {
			t.Errorf("%s = %v was refused with %d", field, values[0], code)
		}
		if qoe, _ := sendSession(t, vodReport(t, map[string]any{field: values[1]})); qoe != nil {
			t.Errorf("%s = %v was forwarded", field, values[1])
		}
	}
}

// A histogram becomes one row per bucket, so one report must not carry more
// than a viewer can have watched.
func TestPlaybackSessionDropsImpossibleRetention(t *testing.T) {
	many := func(n int) ([]int, []float64) {
		buckets, seconds := make([]int, n), make([]float64, n)
		for i := range n {
			buckets[i], seconds[i] = i, 1
		}
		return buckets, seconds
	}
	tooMany, tooManySeconds := many(1001)
	most, mostSeconds := many(1000)

	qoe, _ := sendSession(t, vodReport(t, nil))
	if qoe == nil || !slices.Equal(qoe.GetRetentionBuckets(), []uint32{5, 6, 20}) || qoe.GetMaxBucketReached() != 20 || qoe.GetBucketWidthS() != 2 {
		t.Fatalf("an ordinary report was changed: %v", qoe)
	}
	qoe, _ = sendSession(t, vodReport(t, map[string]any{"assetDurationS": 6000, "playedMs": 1000000, "retentionBuckets": most, "retentionSecondsWatched": mostSeconds}))
	if len(qoe.GetRetentionBuckets()) != 1000 {
		t.Errorf("a long watch kept %d of 1000 buckets", len(qoe.GetRetentionBuckets()))
	}

	for name, changes := range map[string]map[string]any{
		"more buckets than a report may hold": {"assetDurationS": 6000, "retentionBuckets": tooMany, "retentionSecondsWatched": tooManySeconds},
		"a bucket past the end":               {"retentionBuckets": []int{301}, "retentionSecondsWatched": []float64{1}},
		"the same bucket twice":               {"retentionBuckets": []int{5, 5}, "retentionSecondsWatched": []float64{1, 1}},
		"more seconds than a bucket is wide":  {"retentionBuckets": []int{5}, "retentionSecondsWatched": []float64{3.1}},
		"negative seconds":                    {"retentionBuckets": []int{5}, "retentionSecondsWatched": []float64{-1}},
		"arrays of different lengths":         {"retentionBuckets": []int{5, 6}, "retentionSecondsWatched": []float64{1}},
		"buckets without a timeline":          {"bucketWidthS": 0},
	} {
		qoe, code := sendSession(t, vodReport(t, changes))
		if qoe == nil {
			t.Errorf("%s: the whole report was dropped with %d", name, code)
		} else if len(qoe.GetRetentionBuckets()) != 0 || len(qoe.GetRetentionSecondsWatched()) != 0 {
			t.Errorf("%s: forwarded %d buckets", name, len(qoe.GetRetentionBuckets()))
		}
	}

	// The bucket width marks a report as a sample of the retention curve.
	for name, changes := range map[string]map[string]any{
		"a position past the end": {"maxBucketReached": 302},
		"a bucket of two hours":   {"bucketWidthS": 7200, "assetDurationS": 86400, "maxBucketReached": 1},
		"a video of 100 years":    {"assetDurationS": 3153600000},
		"no duration":             {"assetDurationS": 0},
	} {
		qoe, _ := sendSession(t, vodReport(t, changes))
		if qoe == nil || qoe.GetBucketWidthS() != 0 || qoe.GetAssetDurationS() != 0 || qoe.GetMaxBucketReached() != 0 || len(qoe.GetRetentionBuckets()) != 0 {
			t.Errorf("%s: forwarded %v", name, qoe)
		}
	}
}

func TestBeaconsBoundTheirText(t *testing.T) {
	long := strings.Repeat("é", 200)
	changes := map[string]any{}
	for _, field := range []string{"flushReason", "contentType", "playerType", "protocol", "connectionType", "playerVersion", "errorCode"} {
		changes[field] = long
	}
	qoe, _ := sendSession(t, vodReport(t, changes))
	for name, text := range map[string]string{
		"flush reason": qoe.GetFlushReason(), "content type": qoe.GetContentType(), "player type": qoe.GetPlayerType(), "protocol": qoe.GetProtocol(),
		"connection type": qoe.GetConnectionType(), "player version": qoe.GetPlayerVersion(), "error code": qoe.GetErrorCode(),
	} {
		if text != strings.Repeat("é", 32) {
			t.Errorf("%s of a session has %d bytes", name, len(text))
		}
	}

	resource := fmt.Sprintf(`{"kind":%q,"url":"https://edge/x","cacheStatus":%q}`, long, long)
	sink := &fakeSink{}
	resolver := &fakeResolver{stream: &commodorepb.ResolvePlaybackIDResponse{TenantId: "11111111-1111-1111-1111-111111111111"}}
	body := fmt.Sprintf(`{"contentId":"demo","traceId":%q,"sessionId":%q,"outcome":%q,"errorCode":%q,"playerType":%q,"resources":[%s]}`,
		strings.Repeat("t", 300), strings.Repeat("s", 300), long, long, long, strings.TrimSuffix(strings.Repeat(resource+",", 9), ","))
	postBoot(newTestBootHandler(resolver, sink, true), body)
	if len(sink.triggers) != 1 {
		t.Fatalf("forwarded %d boot reports", len(sink.triggers))
	}
	boot := sink.triggers[0].GetPlaybackBootTrace()
	for name, text := range map[string]string{
		"outcome": boot.GetOutcome(), "error code": boot.GetErrorCode(), "player type": boot.GetPlayerType(),
		"resource kind": boot.GetResources()[0].GetKind(), "cache status": boot.GetResources()[0].GetCacheStatus(),
	} {
		if len(text) != 64 {
			t.Errorf("%s of a boot trace has %d bytes", name, len(text))
		}
	}
	if len(boot.GetTraceId()) > 256 || len(boot.GetSessionId()) > 256 {
		t.Errorf("trace ID has %d bytes, session ID %d", len(boot.GetTraceId()), len(boot.GetSessionId()))
	}
}
