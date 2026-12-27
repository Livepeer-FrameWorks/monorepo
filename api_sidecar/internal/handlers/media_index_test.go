package handlers

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// writeTestIndex writes an index with one track and the given inputLocalVars, as Mist stores them.
func writeTestIndex(t *testing.T, path, vars string) {
	t.Helper()
	key := func(b []byte, name string) []byte {
		return append(binary.BigEndian.AppendUint16(b, uint16(len(name))), name...)
	}
	payload := append(key([]byte{0xe0}, "inputLocalVars"), 0x02)
	payload = append(binary.BigEndian.AppendUint32(payload, uint32(len(vars))), vars...)
	payload = append(key(append(key(payload, "tracks"), 0xe0), "video"), 0xe0)
	payload = append(payload, 0, 0, 0xee, 0, 0, 0xee, 0, 0, 0xee)
	data := append(binary.BigEndian.AppendUint32([]byte("DTSC"), uint32(len(payload))), payload...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeTestIndexEndingAt writes an index like writeTestIndex whose one
// video track ends at lastMs.
func writeTestIndexEndingAt(t *testing.T, path, vars string, lastMs uint64) {
	t.Helper()
	key := func(b []byte, name string) []byte {
		return append(binary.BigEndian.AppendUint16(b, uint16(len(name))), name...)
	}
	payload := append(key([]byte{0xe0}, "inputLocalVars"), 0x02)
	payload = append(binary.BigEndian.AppendUint32(payload, uint32(len(vars))), vars...)
	payload = append(key(append(key(payload, "tracks"), 0xe0), "video"), 0xe0)
	payload = append(key(payload, "type"), 0x02)
	payload = append(binary.BigEndian.AppendUint32(payload, 5), "video"...)
	payload = append(key(payload, "lastms"), 0x01)
	payload = binary.BigEndian.AppendUint64(payload, lastMs)
	payload = append(payload, 0, 0, 0xee, 0, 0, 0xee, 0, 0, 0xee)
	data := append(binary.BigEndian.AppendUint32([]byte("DTSC"), uint32(len(payload))), payload...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func useTestIndexRules(t *testing.T, rules map[string]mist.IndexRule) {
	t.Helper()
	previous := mediaIndexRules.Load()
	mediaIndexRules.Store(nil)
	setMediaIndexRules(rules)
	t.Cleanup(func() { mediaIndexRules.Store(previous) })
}

func TestLocalIndexVersionFollowsMistRules(t *testing.T) {
	dir := t.TempDir()
	mkv, mp4, flac := filepath.Join(dir, "a.mkv.dtsh"), filepath.Join(dir, "a.MP4.dtsh"), filepath.Join(dir, "a.flac.dtsh")
	writeTestIndex(t, mkv, `{"version":2}`)
	writeTestIndex(t, mp4, `{"moov":40}`)
	writeTestIndex(t, flac, `{}`)

	useTestIndexRules(t, nil)
	if got := localIndexVersion(mkv); got != nil || len(reportedMediaIndexRules()) != 0 {
		t.Fatalf("version without any rules = %d", *got)
	}
	setMediaIndexRules(map[string]mist.IndexRule{"mp4": {Field: "mp4_input_version", Version: 5}, "mkv": {Field: "version", Version: 9}})
	if got := localIndexVersion(mkv); got == nil || *got != 2 {
		t.Fatalf("mkv version = %v, want 2", got)
	}
	if got := localIndexVersion(mp4); got == nil || *got != 0 {
		t.Fatalf("mp4 version = %v, want 0 for an index from before versions", got)
	}
	if got := localIndexVersion(flac); got != nil {
		t.Fatalf("flac version = %d, want none", *got)
	}
	if got := localIndexVersion(filepath.Join(dir, "missing.mkv.dtsh")); got != nil {
		t.Fatalf("missing index version = %d", *got)
	}
	// A failed inventory read keeps the known rules.
	setMediaIndexRules(nil)
	rules := reportedMediaIndexRules()
	if len(rules) != 2 || rules[0].GetFormat() != "mkv" || rules[0].GetVersion() != 9 || rules[1].GetFormat() != "mp4" || rules[1].GetVersion() != 5 {
		t.Fatalf("reported rules = %v", rules)
	}
}

// A node that only read the media from storage has no copy to list, so its rebuilt index must be reported
// on its own: otherwise storage keeps the outdated index and every node rebuilds it again.
func TestRelayReportsIndexWithoutLocalMedia(t *testing.T) {
	useTestIndexRules(t, map[string]mist.IndexRule{"mkv": {Field: "version", Version: 9}})
	type report struct {
		kind, hash, path string
		version          int64
		replaces         bool
	}
	var reports []report
	previous := sendMediaIndexBuilt
	sendMediaIndexBuilt = func(kind, hash, path string, version int64, replaces bool) error {
		reports = append(reports, report{kind, hash, path, version, replaces})
		return nil
	}
	t.Cleanup(func() { sendMediaIndexBuilt = previous })

	dir := t.TempDir()
	media := filepath.Join(dir, "0123456789abcdef0123.mkv")
	writeTestIndex(t, media+".dtsh", `{"version":9}`)
	handoff := NewRelayFreezeHandoff()
	handoff.OnLocalDtshGenerated("vod", "0123456789abcdef0123", media+".dtsh", true)
	// A processing source's index is never stored, and a format without versions has nothing to compare.
	handoff.OnLocalDtshGenerated("upload", "0123456789abcdef0123", media+".dtsh", false)
	flac := filepath.Join(dir, "0123456789abcdef0123.flac.dtsh")
	writeTestIndex(t, flac, `{}`)
	handoff.OnLocalDtshGenerated("vod", "0123456789abcdef0123", flac, false)

	want := report{"vod", "0123456789abcdef0123", media, 9, true}
	if len(reports) != 1 || reports[0] != want {
		t.Fatalf("reports = %+v, want only %+v", reports, want)
	}
}
