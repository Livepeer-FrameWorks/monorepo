package cmd

import (
	"context"
	"fmt"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// assetRestoreTrack is one track of a restore source: its first packet and the
// end of its last one, in milliseconds, or -1 for a track without packets,
// and how many packets it has (0 when the packets were not read).
type assetRestoreTrack struct {
	Index   int
	Type    string
	Codec   string
	StartMs int64
	EndMs   int64
	Packets int
}

// probeAssetRestoreTracks reads every track of a restore source, with each
// packet when withPackets is set (a full read of the media).
var probeAssetRestoreTracks = probeAssetRestoreSourceTracks

func probeAssetRestoreSourceTracks(ctx context.Context, from string, withPackets bool) ([]assetRestoreTrack, error) {
	target, protocols := from, "http,https,tcp,tls,crypto"
	if !strings.HasPrefix(from, "https://") && !strings.HasPrefix(from, "http://") {
		path, err := filepath.Abs(from)
		if err != nil {
			return nil, err
		}
		target, protocols = path, "file"
	}
	args := []string{"-v", "error", "-protocol_whitelist", protocols, "-format_whitelist", "matroska,webm,mov,mp4,mpegts",
		"-show_entries", "stream=index,codec_name,codec_type"}
	if withPackets {
		args = append(args, "-show_entries", "packet=stream_index,pts_time,duration_time")
	}
	out, err := exec.CommandContext(ctx, "ffprobe", append(args, "-of", "compact", target)...).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe could not read the tracks of %s: %w", redactURL(from), probeFailure(err))
	}
	return parseAssetRestoreTracks(string(out)), nil
}

// parseAssetRestoreTracks reads ffprobe's compact stream and packet lines.
func parseAssetRestoreTracks(out string) []assetRestoreTrack {
	var tracks []assetRestoreTrack
	starts, ends, packets := map[int]int64{}, map[int]int64{}, map[int]int{}
	for _, line := range strings.Split(out, "\n") {
		section, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		fields := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				fields[k] = v
			}
		}
		switch section {
		case "stream":
			index, err := strconv.Atoi(fields["index"])
			if err == nil {
				tracks = append(tracks, assetRestoreTrack{Index: index, Type: fields["codec_type"], Codec: fields["codec_name"]})
			}
		case "packet":
			index, err := strconv.Atoi(fields["stream_index"])
			pts, ptsErr := strconv.ParseFloat(fields["pts_time"], 64)
			if err != nil || ptsErr != nil {
				continue
			}
			duration, _ := strconv.ParseFloat(fields["duration_time"], 64) //nolint:errcheck // an unknown duration counts as 0
			start, end := int64(math.Round(pts*1000)), int64(math.Round((pts+max(duration, 0))*1000))
			if first, seen := starts[index]; !seen || start < first {
				starts[index] = start
			}
			ends[index] = max(ends[index], end)
			packets[index]++
		}
	}
	for i := range tracks {
		tracks[i].StartMs, tracks[i].EndMs = -1, -1
		if start, ok := starts[tracks[i].Index]; ok {
			tracks[i].StartMs, tracks[i].EndMs, tracks[i].Packets = start, ends[tracks[i].Index], packets[tracks[i].Index]
		}
	}
	return tracks
}

// trackGapToleranceMs is how far an audio or video track may start after the
// media's start or end before its end: two seconds, or one percent of a longer
// recording. Encoders end tracks a frame or a few audio packets apart.
func trackGapToleranceMs(mediaMs int64) int64 { return max(2000, mediaMs/100) }

// stillImageIntervalMs is the shortest mean time between the pictures of an
// image-codec track of still images: the JPEG thumbnail tracks Mist writes
// into chapters carry one picture every few seconds, video several a second.
const stillImageIntervalMs = 1000

// isMainMediaTrack reports whether a track is the recording's audio or video,
// held to the span and layout rules. Every audio track and every video track
// is, except a video-typed track of still images (mist.IsImageVideoCodec, as
// in dvrpolicy.IsMediaTrack): one picture, or pictures at least a second
// apart on average. An image-codec track without packets, or with pictures
// closer together, is judged as video.
func isMainMediaTrack(track assetRestoreTrack) bool {
	switch track.Type {
	case "audio":
		return true
	case "video":
		return !mist.IsImageVideoCodec(track.Codec) || !isStillImageTrack(track)
	}
	return false
}

func isStillImageTrack(track assetRestoreTrack) bool {
	span := track.EndMs - track.StartMs
	switch {
	case track.StartMs < 0:
		return false
	case track.Packets <= 1:
		return span <= stillImageIntervalMs || track.Packets == 1
	default:
		return span/int64(track.Packets-1) >= stillImageIntervalMs
	}
}

// mainMediaSpan is the first packet and the end of the last packet of the main
// audio and video tracks, or ok=false when they hold no packets. It is the
// media's duration when the container states none, as Mist-written chapters
// often do not.
func mainMediaSpan(tracks []assetRestoreTrack) (start, end int64, ok bool) {
	start = math.MaxInt64
	for _, track := range tracks {
		if isMainMediaTrack(track) && track.StartMs >= 0 {
			start, end, ok = min(start, track.StartMs), max(end, track.EndMs), true
		}
	}
	if !ok || end <= start {
		return 0, 0, false
	}
	return start, end, true
}

// checkAssetRestoreTracks refuses a restore source whose main audio or video
// tracks do not all cover the media from its start to its end, and, unless
// allowLayoutChange, one whose audio and video tracks are not the stored
// media's in type, codec and order. stored is nil when the stored media's
// tracks are unknown.
func checkAssetRestoreTracks(tracks, stored []assetRestoreTrack, allowLayoutChange bool) error {
	var av []assetRestoreTrack
	for _, track := range tracks {
		if isMainMediaTrack(track) {
			av = append(av, track)
		}
	}
	mediaStart, mediaEnd, ok := mainMediaSpan(tracks)
	if len(av) == 0 || !ok {
		return fmt.Errorf("the restore source has no audio or video media")
	}
	tolerance := trackGapToleranceMs(mediaEnd - mediaStart)
	var problems []string
	for _, track := range av {
		name := fmt.Sprintf("%s track %d (%s)", track.Type, track.Index, track.Codec)
		switch {
		case track.StartMs < 0:
			problems = append(problems, name+" has no media")
		case track.StartMs-mediaStart > tolerance:
			problems = append(problems, fmt.Sprintf("%s starts at %s s, the media at %s s", name, seconds(track.StartMs), seconds(mediaStart)))
		case mediaEnd-track.EndMs > tolerance:
			problems = append(problems, fmt.Sprintf("%s ends at %s s, the media at %s s", name, seconds(track.EndMs), seconds(mediaEnd)))
		}
	}
	if stored != nil && !allowLayoutChange && !slices.Equal(trackLayout(av), trackLayout(stored)) {
		problems = append(problems, fmt.Sprintf("tracks differ from the stored media: %s, stored %s (pass --allow-track-change if intended)",
			strings.Join(trackLayout(av), ", "), strings.Join(trackLayout(stored), ", ")))
	}
	if len(problems) > 0 {
		return fmt.Errorf("refusing the restore source: %s", strings.Join(problems, "; "))
	}
	return nil
}

// trackLayout is the type and codec of each main audio and video track, in
// order. An image-codec track whose packets were not read (the stored media
// is probed without them) cannot be told from still images and is left out.
func trackLayout(tracks []assetRestoreTrack) []string {
	var layout []string
	for _, track := range tracks {
		if isMainMediaTrack(track) && (track.StartMs >= 0 || !mist.IsImageVideoCodec(track.Codec)) {
			layout = append(layout, track.Type+"/"+track.Codec)
		}
	}
	return layout
}

func seconds(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }

// writeAssetRestoreTracks prints each track of the restore source.
func writeAssetRestoreTracks(w io.Writer, tracks []assetRestoreTrack) {
	for _, track := range tracks {
		span := "no media"
		if track.StartMs >= 0 {
			span = seconds(track.StartMs) + "-" + seconds(track.EndMs) + " s"
		}
		_, _ = fmt.Fprintf(w, "track %d %s %s %s\n", track.Index, track.Type, track.Codec, span)
	}
}

// assetRepairPollInterval is how often a repair reads the asset's state while
// it waits for the nodes and the index.
var assetRepairPollInterval = 5 * time.Second

// waitForRepairedMedia waits until no node lists a copy of the asset whose
// size is not the repaired size and the stored index describes the repaired
// media, printing what is still outstanding whenever it changes. Relay caches
// carry no size and are not listed; they are dropped with the request Foghorn
// sends at publish.
func waitForRepairedMedia(ctx context.Context, w io.Writer, inspect func(context.Context) (*foghornpb.InspectAssetResponse, error), size int64, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := ""
	for {
		report, err := inspect(ctx)
		pending := ""
		if err != nil {
			pending = "asset state could not be read: " + err.Error()
		} else {
			pending = strings.Join(repairOutstanding(report, size), "; ")
		}
		if pending == "" {
			_, _ = fmt.Fprintln(w, "Repair complete: every node copy and the stored index describe the repaired media")
			return nil
		}
		if pending != last {
			_, _ = fmt.Fprintf(w, "Waiting: %s\n", pending)
			last = pending
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the repaired media is published, but after %s: %s", timeout, pending)
		case <-time.After(assetRepairPollInterval):
		}
	}
}

// repairOutstanding lists what still disagrees with the repaired media.
func repairOutstanding(report *foghornpb.InspectAssetResponse, size int64) []string {
	var pending []string
	for _, node := range report.GetNodeCopies() {
		if node.GetSizeBytes() > 0 && node.GetSizeBytes() != size {
			pending = append(pending, fmt.Sprintf("%s holds %d bytes, a previous version", node.GetNodeId(), node.GetSizeBytes()))
		}
	}
	for _, cache := range report.GetRelayCaches() {
		if cache.GetTotalSizeBytes() > 0 && cache.GetTotalSizeBytes() != size {
			pending = append(pending, fmt.Sprintf("%s holds a relay cache of a %d-byte version", cache.GetNodeId(), cache.GetTotalSizeBytes()))
		}
	}
	// Only the drops of this version count, and only from nodes that are
	// online: an offline node is told again when it returns.
	for _, drop := range report.GetVersionDrops() {
		if drop.GetCurrentSizeBytes() != size || !drop.GetNodeOnline() {
			continue
		}
		switch drop.GetOutcome() {
		case "refused":
			pending = append(pending, fmt.Sprintf("%s refused to drop the previous version (told %d times): %s", drop.GetNodeId(), drop.GetTellCount(), drop.GetReason()))
		case "told":
			pending = append(pending, fmt.Sprintf("%s has not answered the drop of the previous version (told %d times)", drop.GetNodeId(), drop.GetTellCount()))
		}
	}
	switch {
	case report.GetIndexProblem() != "":
		pending = append(pending, report.GetIndexProblem())
	case report.GetActiveDtshKey() == "" || report.IndexEndMs == nil:
		pending = append(pending, "the index of the repaired media is not stored yet")
	}
	return pending
}
