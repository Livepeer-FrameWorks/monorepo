package mist

import (
	"slices"
	"strings"
)

// CodecSets is a Mist connector's "codecs" capability: alternative
// combinations, each a list of slots, each slot a list of codec entries.
// An entry is a Mist codec name ("H264"), "@<type>" for any track of a type
// ("@meta"), or "*" for any track; a "+" after the optional "@" lets the slot
// take every matching track instead of one.
type CodecSets [][][]string

// PlaybackTrack is one valid track of a stream, in Mist's terms: Type is
// "video", "audio" or "meta" and Codec is Mist's codec name ("H264", "AAC",
// "opus", "subtitle", ...).
type PlaybackTrack struct {
	Type    string
	Codec   string
	BFrames bool
}

// SelectPlaybackTracks ports Mist's Util::wouldSelect for a viewer that
// requests no specific tracks and sends no User-Agent, which is how Mist
// decides the tracks json_<stream>.js counts as simul_tracks. It returns the
// indices into tracks that the connector would play together. A connector
// without codecs plays every track; noBFrames excludes video tracks that
// carry B-frames, as Mist's "nobframes" method flag does. Which track a
// single-choice slot takes follows the order of tracks.
func SelectPlaybackTracks(codecs CodecSets, noBFrames bool, tracks []PlaybackTrack) []int {
	var selected []int
	if len(codecs) == 0 {
		for i, track := range tracks {
			if noBFrames && track.BFrames {
				continue
			}
			selected = append(selected, i)
		}
		return selected
	}

	supported := make([]int, 0, len(tracks))
	for i, track := range tracks {
		if codecsSupport(codecs, track) {
			supported = append(supported, i)
		}
	}

	// Mist picks the combination that can carry the most tracks; the first
	// one wins a tie, and the first one is used when none matches.
	best, bestCount := 0, 0
	for index, combination := range codecs {
		count := 0
		for _, slot := range combination {
			for _, raw := range slot {
				entry := parseCodecEntry(raw)
				for _, i := range supported {
					if entry.matches(tracks[i]) {
						count++
						if !entry.multi {
							break
						}
					}
				}
			}
		}
		if count > bestCount {
			best, bestCount = index, count
		}
	}

	chosen := make(map[int]bool, len(tracks))
	for _, slot := range codecs[best] {
		if len(slot) == 0 || len(supported) == 0 {
			continue
		}
		found, multiFind := false, false
		for _, raw := range slot {
			entry := parseCodecEntry(raw)
			if entry.multi {
				multiFind = true
			}
			if found {
				continue
			}
			for _, i := range selected {
				if entry.matches(tracks[i]) {
					found = true
					break
				}
			}
		}
		if found && !multiFind {
			continue
		}
		for _, i := range supported {
			for _, raw := range slot {
				entry := parseCodecEntry(raw)
				if found && !entry.multi {
					continue
				}
				if !entry.matches(tracks[i]) {
					continue
				}
				if noBFrames && tracks[i].BFrames {
					break
				}
				if !chosen[i] {
					chosen[i] = true
					selected = append(selected, i)
				}
				found = true
				if !entry.multi {
					break
				}
			}
		}
	}
	slices.Sort(selected)
	return selected
}

type codecEntry struct {
	value  string
	byType bool
	multi  bool
}

func parseCodecEntry(raw string) codecEntry {
	entry := codecEntry{value: raw}
	if strings.HasPrefix(entry.value, "@") {
		entry.byType = true
		entry.value = entry.value[1:]
	}
	if strings.HasPrefix(entry.value, "+") {
		entry.multi = true
		entry.value = entry.value[1:]
	}
	return entry
}

func (e codecEntry) matches(track PlaybackTrack) bool {
	if e.value == "*" {
		return true
	}
	if e.byType {
		return track.Type == e.value
	}
	return track.Codec == e.value
}

func codecsSupport(codecs CodecSets, track PlaybackTrack) bool {
	for _, combination := range codecs {
		for _, slot := range combination {
			for _, raw := range slot {
				if parseCodecEntry(raw).matches(track) {
					return true
				}
			}
		}
	}
	return false
}
