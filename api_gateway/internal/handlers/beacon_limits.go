package handlers

import (
	"encoding/json"
	"fmt"
	"math"
	"unicode/utf8"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Anyone who knows a public playback ID can send a viewer report for it, so a
// report is held to what one player can have seen. The counters are deltas since
// the player's previous report, about 30 seconds earlier; a tab the browser
// froze can take much longer, but not more than a day.
const (
	beaconMaxWindowMs       = 24 * 60 * 60 * 1000
	beaconMaxFrames         = beaconMaxWindowMs / 1000 * 240
	beaconMaxBitrateSeconds = beaconMaxWindowMs / 1000 * 1_000_000_000
	beaconMaxEvents         = 10_000

	// The player's buckets are 2 to 30 seconds wide. One report writes one row
	// per bucket.
	beaconMaxBucketWidthS     = 3600
	beaconMaxAssetDurationS   = 30 * 24 * 60 * 60
	beaconMaxRetentionBuckets = 1000

	// beaconMaxLabel bounds the text that is stored in low-cardinality columns.
	beaconMaxLabel     = 64
	beaconMaxID        = 256
	beaconMaxResources = 64
)

// beaconCount is a count or duration measured by a browser. Browsers measure
// time in fractions of a millisecond, so it is rounded to a whole number.
type beaconCount uint64

func (n *beaconCount) UnmarshalJSON(data []byte) error {
	var value *float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value == nil {
		return nil
	}
	if *value < 0 || *value > math.MaxInt64/2 {
		return fmt.Errorf("%v is not a count", *value)
	}
	*n = beaconCount(math.Round(*value))
	return nil
}

// possible reports whether one player can have counted the report's values
// since its previous report.
func (b *playbackSessionBody) possible() bool {
	for _, count := range []struct{ value, limit uint64 }{
		{uint64(b.PlayedMs), beaconMaxWindowMs},
		{uint64(b.RebufferMs), beaconMaxWindowMs},
		{uint64(b.SeekWaitMs), beaconMaxWindowMs},
		{uint64(b.LiveEdgeLatencyMs), beaconMaxWindowMs},
		{uint64(b.FramesDecoded), beaconMaxFrames},
		{uint64(b.FramesDropped), beaconMaxFrames},
		{uint64(b.FramesCorrupted), beaconMaxFrames},
		{uint64(b.BitrateBpsSeconds), beaconMaxBitrateSeconds},
		{uint64(b.RebufferCount), beaconMaxEvents},
		{uint64(b.AbrUpswitchCount), beaconMaxEvents},
		{uint64(b.AbrDownswitchCount), beaconMaxEvents},
	} {
		if count.value > count.limit {
			return false
		}
	}
	return true
}

// applyTimeline copies the VOD timeline, the furthest position and the
// retention histogram to qoe. A timeline the position does not fit is left out
// with everything on it: a positive bucket width marks the report as a sample of
// the retention curve. A histogram a viewer cannot have watched is left out alone.
func (b *playbackSessionBody) applyTimeline(qoe *ipcpb.PlaybackSessionQoe) {
	width, duration := uint64(b.BucketWidthS), uint64(b.AssetDurationS)
	// The duration is rounded to a second.
	onTimeline := func(bucket uint32) bool { return uint64(bucket)*width <= duration+1 }
	if width == 0 || width > beaconMaxBucketWidthS || duration > beaconMaxAssetDurationS || !onTimeline(b.MaxBucketReached) {
		return
	}
	qoe.BucketWidthS, qoe.AssetDurationS, qoe.MaxBucketReached = b.BucketWidthS, b.AssetDurationS, b.MaxBucketReached

	if len(b.RetentionBuckets) != len(b.RetentionSecondsWatched) || len(b.RetentionBuckets) > beaconMaxRetentionBuckets {
		return
	}
	seen := make(map[uint32]struct{}, len(b.RetentionBuckets))
	for i, bucket := range b.RetentionBuckets {
		seconds := float64(b.RetentionSecondsWatched[i])
		if _, twice := seen[bucket]; twice || !onTimeline(bucket) || seconds < 0 || seconds > float64(width)+1 {
			return
		}
		seen[bucket] = struct{}{}
	}
	qoe.RetentionBuckets, qoe.RetentionSecondsWatched = b.RetentionBuckets, b.RetentionSecondsWatched
}

// beaconText cuts text that a browser sent to at most limit bytes, at the end
// of a character.
func beaconText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func beaconLabel(text string) string { return beaconText(text, beaconMaxLabel) }
