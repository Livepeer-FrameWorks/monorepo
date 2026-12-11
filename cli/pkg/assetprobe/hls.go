package assetprobe

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

type hlsSegment struct {
	ref        string
	start      float64
	continuity int
}

type hlsPlaylist struct {
	variant  string
	segments []hlsSegment
	duration float64
	longest  float64
	ended    bool
}

func parseHLS(body []byte) (hlsPlaylist, error) {
	var result hlsPlaylist
	lines := strings.Split(string(body), "\n")
	if strings.TrimSpace(lines[0]) != "#EXTM3U" {
		return result, errors.New("edge returned an invalid HLS playlist")
	}
	var duration float64
	var variant bool
	var continuity int
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			variant = true
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			d, err := strconv.ParseFloat(value, 64)
			if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 {
				return result, errors.New("HLS playlist contains an invalid segment duration")
			}
			duration = d
		case line == "#EXT-X-ENDLIST":
			result.ended = true
		case line == "#EXT-X-DISCONTINUITY":
			continuity++
		case strings.HasPrefix(line, "#EXT-X-MAP:") || strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			return result, errors.New("HLS output requires initialization segments or byte ranges")
		case line == "" || strings.HasPrefix(line, "#"):
		case variant:
			result.variant = line
			return result, nil
		case duration > 0:
			result.segments = append(result.segments, hlsSegment{ref: line, start: result.duration, continuity: continuity})
			result.duration += duration
			result.longest = max(result.longest, duration)
			duration = 0
		default:
			return result, errors.New("HLS playlist contains a segment without a duration")
		}
	}
	if !result.ended || len(result.segments) == 0 || duration != 0 {
		return result, errors.New("edge did not return a complete VOD HLS playlist")
	}
	return result, nil
}

func hlsReference(parent *url.URL, raw string) (*url.URL, error) {
	ref, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("HLS playlist contains an invalid URI")
	}
	return parent.ResolveReference(ref), nil
}

func (v viewer) loadHLS(ctx context.Context, raw string) (hlsPlaylist, *url.URL, error) {
	if raw == "" {
		return hlsPlaylist{}, nil, errors.New("edge did not advertise HLS")
	}
	target, err := parsePlaybackURL(raw)
	if err != nil {
		return hlsPlaylist{}, nil, err
	}
	for range 2 {
		body, parent, fetchErr := v.fetch(ctx, target, playlistMaxBytes)
		if fetchErr != nil {
			return hlsPlaylist{}, nil, fetchErr
		}
		playlist, parseErr := parseHLS(body)
		if parseErr != nil {
			return hlsPlaylist{}, nil, parseErr
		}
		if playlist.variant == "" {
			return playlist, parent, nil
		}
		target, err = hlsReference(parent, playlist.variant)
		if err != nil {
			return hlsPlaylist{}, nil, err
		}
	}
	return hlsPlaylist{}, nil, errors.New("edge returned nested HLS master playlists")
}

func (v viewer) inspectHLS(ctx context.Context, raw string) []Step {
	playlist, parent, err := v.loadHLS(ctx, raw)
	if err != nil {
		return []Step{failed("HLS playlist", err)}
	}
	if err = durationMismatch(playlist.duration, v.opts.DurationSeconds, max(2, min(12, 2*playlist.longest))); err != nil {
		return []Step{failed("HLS playlist", err)}
	}
	steps := []Step{{Name: "HLS playlist", Detail: fmt.Sprintf("%.2fs, %d segments", playlist.duration, len(playlist.segments))}}
	middle := len(playlist.segments) - 1
	for i, segment := range playlist.segments[1:] {
		if segment.start > playlist.duration/2 {
			middle = i
			break
		}
	}
	var firstPTS *float64
	for _, sample := range []struct {
		name string
		idx  int
	}{{"start", 0}, {"middle", middle}, {"end", len(playlist.segments) - 1}} {
		segment := playlist.segments[sample.idx]
		step := Step{Name: "HLS " + sample.name, RequestedSeconds: &segment.start}
		packets, sampleErr := v.inspectHLSSegment(ctx, parent, segment.ref)
		if sampleErr != nil {
			step.Error = sampleErr.Error()
		} else {
			step.Detail = fmt.Sprintf("media packets present in segment %d", sample.idx+1)
			if sample.name == "start" {
				firstPTS = &packets.first
			}
			if firstPTS != nil && segment.continuity == playlist.segments[0].continuity {
				// MPEG-TS uses a 33-bit clock at 90 kHz. Compare the nearest
				// equivalent time when the sample crosses a wrap boundary.
				const ptsPeriod = float64(1<<33) / 90000
				delta := math.Remainder(packets.first-*firstPTS-segment.start, ptsPeriod)
				observed := segment.start + delta
				step.ObservedSeconds = &observed
				if math.Abs(delta) > 3 {
					step.Error = fmt.Sprintf("first packet was %.2fs from the segment's expected timestamp", math.Abs(delta))
				}
			}
		}
		steps = append(steps, step)
	}
	return steps
}

func (v viewer) inspectHLSSegment(ctx context.Context, parent *url.URL, ref string) (packetEvidence, error) {
	u, err := hlsReference(parent, ref)
	if err != nil {
		return packetEvidence{}, err
	}
	body, _, err := v.fetch(ctx, u, sampleMaxBytes)
	if err != nil {
		return packetEvidence{}, err
	}
	return readPackets(ctx, v.opts.FFprobe, "pipe:0", "mpegts", "%+#32", body)
}
