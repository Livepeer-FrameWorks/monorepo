// Package dvrprotect keeps the DVR segment files that the segment ledger does not hold. Startup reconciliation
// records them in a hold file in the recording directory; this node's own space reclaim (eviction,
// DropUnsyncedSegment, the disk-pressure directory cleanup) consults it and keeps a held file, or the whole directory
// when any file is held. A delete that removes the recording's data (a tenant's delete, retention end, account
// erasure) removes held files and the hold file with the directory.
//
// A file is held until the ledger holds its segment (a repair recorded it), the file is gone, or an operator releases
// it; an operator release is remembered, so a later reconciliation pass does not hold the file again. A hold file
// that cannot be read holds every file of its directory: media that might fill a ledger gap is never reclaimed on an
// unreadable record.
//
// The hold file is bounded: past MaxHolds names it records that every file of the directory is held (HoldAll)
// instead of the names, until a reconciliation pass holds MaxHolds names or fewer again or an operator releases all.
// Operator releases past MaxHolds names become a release of the whole recording.
package dvrprotect

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// FileName is the hold file in a recording directory (storage/dvr/<stream>/<dvr_hash>/).
const FileName = ".held-segments.json"

// MaxHolds bounds the held and the operator-released names one hold file lists, and with them its size (a name is
// at most 255 bytes, a typical entry about 90 bytes: about 9 MB per list at the cap for typical names).
const MaxHolds = 100_000

// Reasons a file is held.
const (
	// ReasonUntracked: the file has no ledger row and no playlist or journal timing, so no row can be recorded for it.
	ReasonUntracked = "untracked"
	// ReasonLostLocal: the ledger records the segment lost_local while its file is on disk, and the file could not
	// heal the row.
	ReasonLostLocal = "lost_local_on_disk"
)

// AllNames is the name Load reports for a HoldAll hold file.
const AllNames = "*"

// Hold is one held segment file.
type Hold struct {
	Reason    string `json:"reason"`
	SinceUnix int64  `json:"since_unix"`
}

type holdFile struct {
	Segments map[string]Hold `json:"segments,omitempty"`
	// HoldAll holds every file of the directory; set when more than MaxHolds files would be held.
	HoldAll bool `json:"hold_all,omitempty"`
	// Released lists the files an operator released, by release time; they are not held again.
	Released map[string]int64 `json:"released,omitempty"`
	// ReleasedAll: an operator released the whole recording; nothing of it is held again.
	ReleasedAll bool `json:"released_all,omitempty"`
}

// mu serializes read-modify-write cycles of hold files within this process.
var mu sync.Mutex

func loadLocked(dvrDir string) (holdFile, error) {
	data, err := os.ReadFile(filepath.Join(dvrDir, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return holdFile{Segments: map[string]Hold{}, Released: map[string]int64{}}, nil
	}
	if err != nil {
		return holdFile{}, err
	}
	var f holdFile
	if err := json.Unmarshal(data, &f); err != nil {
		return holdFile{}, fmt.Errorf("parse %s: %w", FileName, err)
	}
	if f.Segments == nil {
		f.Segments = map[string]Hold{}
	}
	if f.Released == nil {
		f.Released = map[string]int64{}
	}
	return f, nil
}

// Load returns the held segment files of dvrDir. A missing hold file holds nothing; a HoldAll hold file loads as
// the single name AllNames.
func Load(dvrDir string) (map[string]Hold, error) {
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	if err != nil {
		return nil, err
	}
	if f.HoldAll {
		return map[string]Hold{AllNames: {Reason: "hold_all"}}, nil
	}
	return f.Segments, nil
}

// HoldsAll reports whether every file of dvrDir is held: a HoldAll hold file, or one that cannot be read.
func HoldsAll(dvrDir string) bool {
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	return err != nil || f.HoldAll
}

// Holds reports whether the segment file name of dvrDir is held. An unreadable hold file holds every file.
func Holds(dvrDir, name string) bool {
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	if err != nil || f.HoldAll {
		return true
	}
	_, ok := f.Segments[name]
	return ok
}

// HoldsAny reports whether dvrDir holds any segment file. An unreadable hold file counts as holding.
func HoldsAny(dvrDir string) bool {
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	return err != nil || f.HoldAll || len(f.Segments) > 0
}

// Protect adds holds to dvrDir, except for files an operator released. An existing hold keeps its reason and start
// time.
func Protect(dvrDir string, reasons map[string]string, now time.Time) error {
	if len(reasons) == 0 {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	if err != nil {
		return err
	}
	if f.HoldAll || f.ReleasedAll {
		return nil
	}
	changed := false
	for name, reason := range reasons {
		if _, ok := f.Segments[name]; ok {
			continue
		}
		if _, released := f.Released[name]; released {
			continue
		}
		f.Segments[name] = Hold{Reason: reason, SinceUnix: now.Unix()}
		changed = true
	}
	if !changed {
		return nil
	}
	return writeLocked(dvrDir, f)
}

// Set replaces the holds of dvrDir with reasons (operator releases still apply), ending a HoldAll or replacing an
// unreadable hold file. A reconciliation pass that saw every file of the directory uses it.
func Set(dvrDir string, reasons map[string]string, now time.Time) error {
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	if err != nil {
		f = holdFile{Segments: map[string]Hold{}, Released: map[string]int64{}}
	}
	held := make(map[string]Hold, len(reasons))
	if !f.ReleasedAll {
		for name, reason := range reasons {
			if _, released := f.Released[name]; released {
				continue
			}
			if prev, ok := f.Segments[name]; ok {
				held[name] = prev
				continue
			}
			held[name] = Hold{Reason: reason, SinceUnix: now.Unix()}
		}
	}
	f.Segments, f.HoldAll = held, false
	return writeLocked(dvrDir, f)
}

// Release ends the holds of names because the ledger now holds their segments or their files are gone, and returns
// the released names. Under HoldAll it releases nothing.
func Release(dvrDir string, names []string) ([]string, error) {
	return release(dvrDir, names, false, time.Time{})
}

// ReleaseByOperator ends the holds of names, or of the whole recording when names is empty, and remembers the
// release so the files are not held again. It returns the released names (AllNames for the whole recording).
func ReleaseByOperator(dvrDir string, names []string, now time.Time) ([]string, error) {
	return release(dvrDir, names, true, now)
}

func release(dvrDir string, names []string, operator bool, now time.Time) ([]string, error) {
	mu.Lock()
	defer mu.Unlock()
	f, err := loadLocked(dvrDir)
	if err != nil {
		if !operator || len(names) > 0 {
			return nil, err
		}
		f = holdFile{Segments: map[string]Hold{}, Released: map[string]int64{}}
	}
	if operator && len(names) == 0 {
		err := writeLocked(dvrDir, holdFile{ReleasedAll: true})
		return []string{AllNames}, err
	}
	if f.HoldAll && !operator {
		return nil, nil
	}
	var released []string
	for _, name := range names {
		if _, ok := f.Segments[name]; ok || f.HoldAll {
			released = append(released, name)
		}
		delete(f.Segments, name)
		if operator {
			f.Released[name] = now.Unix()
		}
	}
	if operator && len(f.Released) > MaxHolds {
		f = holdFile{ReleasedAll: true}
	}
	if len(released) == 0 && !operator {
		return nil, nil
	}
	sort.Strings(released)
	return released, writeLocked(dvrDir, f)
}

// writeLocked replaces the hold file atomically and durably (temp file, fsync, rename, directory fsync): a crash
// leaves the previous or the new file. More than MaxHolds held names are written as HoldAll. A file that holds and
// remembers nothing is removed.
func writeLocked(dvrDir string, f holdFile) error {
	if len(f.Segments) > MaxHolds {
		f.Segments, f.HoldAll = nil, true
	}
	if stale, globErr := filepath.Glob(filepath.Join(dvrDir, FileName+".tmp-*")); globErr == nil {
		for _, p := range stale {
			_ = os.Remove(p)
		}
	}
	if len(f.Segments) == 0 && !f.HoldAll && len(f.Released) == 0 && !f.ReleasedAll {
		if err := os.Remove(filepath.Join(dvrDir, FileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return syncDir(dvrDir)
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dvrDir, FileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dvrDir, FileName)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return syncDir(dvrDir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
