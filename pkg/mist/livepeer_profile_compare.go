package mist

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// mistUnknownRateFPS is the rate MistProcLivepeer requests for a rung that
// follows the source when it does not know the source track's rate.
const mistUnknownRateFPS = 25

// LivepeerProfileMismatch compares the transcode profiles a Livepeer gateway
// reports with the profiles a job spec authorises and describes the first
// difference, or returns "" when they would transcode identically. Both sides
// are the raw profiles: the gateway's wire profiles and the job spec's
// target_profiles; the comparison normalises them itself.
//
// The gateway does not forward Mist's profile JSON verbatim: it decodes it into
// lpms' ffmpeg.JsonProfile and re-encodes that struct, which drops every key
// lpms does not know and adds the ones it does (encoder, colorDepth,
// chromaFormat, quality) with zero values. The comparison therefore covers
// exactly the JsonProfile fields, treats their zero values as "unset" the way
// lpms does, and compares frame rates as rationals and GOPs numerically.
//
// A spec rung that sets no fps follows the source, and its accepted rates are
// listed at livepeerFollowSourceRateAccepted; trackFPS are the source track's
// rates as Mist reported them. An explicitly configured rate must match exactly.
func LivepeerProfileMismatch(observed, spec []LivepeerJSONProfile, source SourceMediaInfo, trackFPS ...float64) string {
	observed = normalizeLivepeerProfiles(observed, source, false)
	expected := normalizeLivepeerProfiles(spec, source, false)
	if len(observed) != len(expected) {
		return fmt.Sprintf("profile count: observed %d, expected %d (observed %s, expected %s)",
			len(observed), len(expected), livepeerProfileNames(observed), livepeerProfileNames(expected))
	}
	for i := range observed {
		if diff := livepeerProfileFieldMismatch(observed[i], expected[i], followSourceRates(source, trackFPS)); diff != "" {
			return fmt.Sprintf("profile %d (%s): %s", i, livepeerProfileString(expected[i], "name"), diff)
		}
	}
	return ""
}

// LivepeerProfilesRewritten reports whether the profiles Foghorn answers a
// gateway with differ from the profiles that gateway sent, comparing the
// JsonProfile fields as given with zero values as unset and frame rates exactly.
func LivepeerProfilesRewritten(sent, answered []LivepeerJSONProfile) bool {
	if len(sent) != len(answered) {
		return true
	}
	for i := range sent {
		if livepeerProfileFieldMismatch(sent[i], answered[i], nil) != "" {
			return true
		}
	}
	return false
}

// followSourceRates returns the frame-rate check for a rung that follows the
// source, with the rates measured for this source.
func followSourceRates(source SourceMediaInfo, trackFPS []float64) func(float64) bool {
	return func(observedFPS float64) bool {
		return livepeerFollowSourceRateAccepted(observedFPS, source.FPS, trackFPS)
	}
}

// livepeerProfileFieldMismatch compares one observed profile with one expected
// profile. An expected fps of 0 means the rung follows the source; with
// followSource set its observed rate is checked by followSource, otherwise it
// must be 0 as well.
func livepeerProfileFieldMismatch(observed, expected LivepeerJSONProfile, followSource func(observedFPS float64) bool) string {
	for _, key := range []string{"name", "profile", "encoder"} {
		o, e := livepeerProfileString(observed, key), livepeerProfileString(expected, key)
		if o != e {
			return fmt.Sprintf("%s: observed %q, expected %q", key, o, e)
		}
	}
	for _, key := range []string{"width", "height", "bitrate", "colorDepth", "chromaFormat", "quality"} {
		o, _ := livepeerProfileFloat(observed, key)
		e, _ := livepeerProfileFloat(expected, key)
		if o != e {
			return fmt.Sprintf("%s: observed %v, expected %v", key, o, e)
		}
	}
	oNum, oDen := livepeerProfileFrameRate(observed)
	eNum, eDen := livepeerProfileFrameRate(expected)
	if eNum == 0 && followSource != nil {
		if !followSource(oNum / oDen) {
			return fmt.Sprintf("fps: observed %v/%v for a rung that follows the source", oNum, oDen)
		}
	} else if oNum*eDen != eNum*oDen {
		return fmt.Sprintf("fps: observed %v/%v, expected %v/%v", oNum, oDen, eNum, eDen)
	}
	if o, e := livepeerProfileGOP(observed), livepeerProfileGOP(expected); o != e {
		return fmt.Sprintf("gop: observed %q, expected %q", o, e)
	}
	return ""
}

func livepeerProfileString(profile LivepeerJSONProfile, key string) string {
	s, ok := profile[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

// livepeerProfileFrameRate returns fps/fpsDen with lpms' convention that a
// zero denominator means 1.
func livepeerProfileFrameRate(profile LivepeerJSONProfile) (float64, float64) {
	num, _ := livepeerProfileFloat(profile, "fps")
	den, _ := livepeerProfileFloat(profile, "fpsDen")
	if den == 0 {
		den = 1
	}
	return math.Round(num), math.Round(den)
}

// livepeerFollowSourceRateAccepted reports whether a gateway may request
// observedFPS for a rung that follows the source: 0 (lpms passes the source
// rate through), Mist's 25 fps unknown-rate fallback, or within 1 fps of a
// measured source rate (Mist's track rate or the gateway's probe). The gateway's
// probe is lpms' r_frame_rate, which reads 90000 for a variable-rate source,
// so it is never the only rate a request can match.
func livepeerFollowSourceRateAccepted(observedFPS, gatewayFPS float64, trackFPS []float64) bool {
	if observedFPS == 0 || observedFPS == mistUnknownRateFPS {
		return true
	}
	for _, rate := range append([]float64{gatewayFPS}, trackFPS...) {
		if rate > 0 && math.Abs(observedFPS-rate) <= 1 {
			return true
		}
	}
	return false
}

// livepeerProfileGOP canonicalises the GOP string: a numeric GOP compares by
// value, and an empty or zero GOP both mean the encoder default.
func livepeerProfileGOP(profile LivepeerJSONProfile) string {
	raw := livepeerProfileString(profile, "gop")
	if raw == "" {
		return "0"
	}
	if v, err := strconv.ParseFloat(raw, 64); err == nil {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return raw
}

func livepeerProfileNames(profiles []LivepeerJSONProfile) string {
	names := make([]string, 0, len(profiles))
	for _, p := range profiles {
		names = append(names, livepeerProfileString(p, "name"))
	}
	return "[" + strings.Join(names, ",") + "]"
}

// LivepeerAuthorizedProfiles matches the raw profiles a Livepeer gateway reports
// against a job spec's raw target_profiles and returns the normalised spec
// profiles the gateway will transcode, or describes the first difference. Mist
// leaves out a profile whose track_retain selected an original track, so the
// gateway may report an in-order subset of the spec in which every omitted
// profile carries track_retain; any other omission, addition or reordering is a
// mismatch. Fields compare as in LivepeerProfileMismatch.
//
// The returned profiles carry no track_retain, a key lpms' strict decoder
// refuses, and a rung that follows the source keeps fps 0, so the gateway passes
// the source rate through instead of encoding at whatever rate either side
// measured.
func LivepeerAuthorizedProfiles(observed, spec []LivepeerJSONProfile, source SourceMediaInfo, trackFPS ...float64) ([]LivepeerJSONProfile, string) {
	observed = normalizeLivepeerProfiles(observed, source, false)
	expected := normalizeLivepeerProfiles(spec, source, false)
	authorized := make([]LivepeerJSONProfile, 0, len(expected))
	next := 0
	for i, want := range expected {
		if next < len(observed) && livepeerProfileString(observed[next], "name") == livepeerProfileString(want, "name") {
			if diff := livepeerProfileFieldMismatch(observed[next], want, followSourceRates(source, trackFPS)); diff != "" {
				return nil, fmt.Sprintf("profile %d (%s): %s", i, livepeerProfileString(want, "name"), diff)
			}
			profile := copyLivepeerProfile(want)
			delete(profile, "track_retain")
			authorized = append(authorized, profile)
			next++
			continue
		}
		if retain, ok := want["track_retain"].(string); !ok || strings.TrimSpace(retain) == "" {
			return nil, fmt.Sprintf("profile %d (%s) missing without track_retain (observed %s, expected %s)",
				i, livepeerProfileString(want, "name"), livepeerProfileNames(observed), livepeerProfileNames(expected))
		}
	}
	if next < len(observed) {
		return nil, fmt.Sprintf("unexpected profile %s (observed %s, expected %s)",
			livepeerProfileString(observed[next], "name"), livepeerProfileNames(observed), livepeerProfileNames(expected))
	}
	return authorized, ""
}
