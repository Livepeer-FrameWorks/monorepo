package control

import (
	"bufio"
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

// readSegmentClockJournal returns the journaled timing per segment name. The last line for a name wins: a writer
// that reuses a name after its playlist was pruned journals the new file's timing after the old one. A missing
// journal is empty; a torn last line is skipped.
func readSegmentClockJournal(dvrDir string) (map[string]dvrSegmentClock, error) {
	f, err := os.Open(filepath.Join(dvrDir, dvrSegmentClockJournalFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]dvrSegmentClock{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	clocks := make(map[string]dvrSegmentClock)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if clock, ok := parseSegmentClockLine(scanner.Text()); ok {
			clocks[clock.name] = clock
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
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
// The append is synced before it returns, so a clock is journaled before the segment can leave the playlist.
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
	f, err := os.OpenFile(filepath.Join(dvrDir, dvrSegmentClockJournalFile), os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	// A line torn by a crash is terminated first, so the next line does not join it.
	out := b.String()
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, readErr := f.ReadAt(last, info.Size()-1); readErr == nil && last[0] != '\n' {
			out = "\n" + out
		}
	}
	if _, err := f.WriteString(out); err != nil {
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
