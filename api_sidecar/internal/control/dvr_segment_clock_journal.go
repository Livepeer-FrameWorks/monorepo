package control

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
)

// dvrSegmentClockJournalFile records, in the recording directory, the ledger timing of every segment the recording's
// playlist listed with a wall-clock anchor. Mist's DVR playlist is a rolling window (targetAge/maxEntries) and it
// keeps the files it prunes from it (nounlink), so a segment whose ledger record did not succeed while the playlist
// listed it would otherwise have a file on disk and no timing anywhere. The journal is written before any ledger
// call, also while the control stream is down, and is the timing source for such a segment's record.
const dvrSegmentClockJournalFile = ".segment-clocks"

// maxSegmentClockJournalBytes bounds the journal file. The periodic pass drops the entries of synced segments and of
// files that are gone, so the journal holds the playlist plus the segments that are on disk and not stored; at 16 MiB
// that is about 250,000 entries, over two weeks of 6 s segments that never reached the ledger. An append that would
// pass the cap first rewrites the journal from the entries still known; if it is still full, the new clocks are not
// journaled (errSegmentClockJournalFull) and those segments are timed only while the playlist lists them.
var maxSegmentClockJournalBytes int64 = 16 << 20

var errSegmentClockJournalFull = errors.New("segment clock journal full")

// readSegmentClockJournal returns the journaled timing per segment name. The last line for a name wins: a writer
// that reuses a name after its playlist was pruned journals the new file's timing after the old one. A missing
// journal is empty. Only newline-terminated lines count: a line a crash cut short is never read, even when its
// prefix parses.
func readSegmentClockJournal(dvrDir string) (map[string]dvrSegmentClock, error) {
	data, err := os.ReadFile(filepath.Join(dvrDir, dvrSegmentClockJournalFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]dvrSegmentClock{}, nil
	}
	if err != nil {
		return nil, err
	}
	clocks := make(map[string]dvrSegmentClock)
	for {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			break
		}
		if clock, ok := parseSegmentClockLine(string(data[:nl])); ok {
			clocks[clock.name] = clock
		}
		data = data[nl+1:]
	}
	return clocks, nil
}

func parseSegmentClockLine(line string) (dvrSegmentClock, bool) {
	fields := strings.Split(line, "\t")
	if len(fields) != 3 || !dvrpolicy.ValidSegmentName(fields[0]) {
		return dvrSegmentClock{}, false
	}
	start, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || start <= 0 {
		return dvrSegmentClock{}, false
	}
	duration, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || duration <= 0 {
		return dvrSegmentClock{}, false
	}
	return dvrSegmentClock{name: fields[0], startMs: start, durationMs: duration}, true
}

// journalSegmentClocks appends every anchored clock whose timing known does not already hold, and adds it to known.
// The append is synced before it returns, so a clock is journaled before the segment can leave the playlist. A tail
// a crash cut short is cut off before the append, so it can never become a complete line.
func journalSegmentClocks(dvrDir string, known map[string]dvrSegmentClock, clocks []dvrSegmentClock) error {
	var b strings.Builder
	var added []dvrSegmentClock
	for _, c := range clocks {
		if c.startMs <= 0 || c.durationMs <= 0 || !dvrpolicy.ValidSegmentName(c.name) {
			continue
		}
		if prev, ok := known[c.name]; ok && prev == c {
			continue
		}
		fmt.Fprintf(&b, "%s\t%d\t%d\n", c.name, c.startMs, c.durationMs)
		added = append(added, c)
	}
	if len(added) == 0 {
		return nil
	}
	path := filepath.Join(dvrDir, dvrSegmentClockJournalFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	size, err := cutTornTail(f)
	if err != nil {
		_ = f.Close()
		return err
	}
	if size+int64(b.Len()) > maxSegmentClockJournalBytes {
		_ = f.Close()
		merged := make(map[string]dvrSegmentClock, len(known)+len(added))
		for name, c := range known {
			merged[name] = c
		}
		for _, c := range added {
			merged[c.name] = c
		}
		if journalBytes(merged) > maxSegmentClockJournalBytes {
			return errSegmentClockJournalFull
		}
		if err := rewriteSegmentClockJournal(dvrDir, merged); err != nil {
			return err
		}
		for _, c := range added {
			known[c.name] = c
		}
		return nil
	}
	if _, err := f.WriteAt([]byte(b.String()), size); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	for _, c := range added {
		known[c.name] = c
	}
	return nil
}

// cutTornTail truncates f after its last newline and returns the resulting size.
func cutTornTail(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size == 0 {
		return 0, nil
	}
	const chunk = 4096
	buf := make([]byte, chunk)
	end := size
	for end > 0 {
		start := max(end-chunk, 0)
		n, err := f.ReadAt(buf[:end-start], start)
		if err != nil && n < int(end-start) {
			return 0, err
		}
		if nl := bytes.LastIndexByte(buf[:end-start], '\n'); nl >= 0 {
			keep := start + int64(nl) + 1
			if keep != size {
				if err := f.Truncate(keep); err != nil {
					return 0, err
				}
			}
			return keep, nil
		}
		end = start
	}
	if err := f.Truncate(0); err != nil {
		return 0, err
	}
	return 0, nil
}

func journalBytes(clocks map[string]dvrSegmentClock) int64 {
	var n int64
	for _, c := range clocks {
		n += int64(len(c.name) + 2 + len(strconv.FormatInt(c.startMs, 10)) + len(strconv.FormatInt(c.durationMs, 10)) + 1)
	}
	return n
}

// rewriteSegmentClockJournal replaces the journal with clocks, atomically: a crash leaves the old or the new journal.
func rewriteSegmentClockJournal(dvrDir string, clocks map[string]dvrSegmentClock) error {
	var b strings.Builder
	for _, c := range clocks {
		fmt.Fprintf(&b, "%s\t%d\t%d\n", c.name, c.startMs, c.durationMs)
	}
	path := filepath.Join(dvrDir, dvrSegmentClockJournalFile)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dvrDir)
}
