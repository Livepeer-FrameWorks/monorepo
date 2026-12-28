// Package dvrprotect keeps the DVR segment files that the segment ledger does not hold. Startup reconciliation
// records them in a hold file in the recording directory; every path that deletes recording media consults it and
// keeps a held file, or the whole directory when any file is held.
//
// A file is held until the ledger holds its segment (a repair recorded it) or an operator releases it. A hold file
// that cannot be read holds every file of its directory: media that might fill a ledger gap is never deleted on an
// unreadable record.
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

// Reasons a file is held.
const (
	// ReasonUntracked: the file has no ledger row and no playlist or journal timing, so no row can be recorded for it.
	ReasonUntracked = "untracked"
	// ReasonLostLocal: the ledger records the segment lost_local while its file is on disk, and the file could not
	// heal the row.
	ReasonLostLocal = "lost_local_on_disk"
)

// Hold is one held segment file.
type Hold struct {
	Reason    string `json:"reason"`
	SinceUnix int64  `json:"since_unix"`
}

type holdFile struct {
	Segments map[string]Hold `json:"segments"`
}

// mu serializes read-modify-write cycles of hold files within this process.
var mu sync.Mutex

// Load returns the held segment files of dvrDir. A missing hold file holds nothing.
func Load(dvrDir string) (map[string]Hold, error) {
	mu.Lock()
	defer mu.Unlock()
	return loadLocked(dvrDir)
}

func loadLocked(dvrDir string) (map[string]Hold, error) {
	data, err := os.ReadFile(filepath.Join(dvrDir, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Hold{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f holdFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse %s: %w", FileName, err)
	}
	if f.Segments == nil {
		f.Segments = map[string]Hold{}
	}
	return f.Segments, nil
}

// Holds reports whether the segment file name of dvrDir is held. An unreadable hold file holds every file.
func Holds(dvrDir, name string) bool {
	held, err := Load(dvrDir)
	if err != nil {
		return true
	}
	_, ok := held[name]
	return ok
}

// HoldsAny reports whether dvrDir holds any segment file. An unreadable hold file counts as holding.
func HoldsAny(dvrDir string) bool {
	held, err := Load(dvrDir)
	return err != nil || len(held) > 0
}

// Protect adds holds to dvrDir. An existing hold keeps its reason and start time.
func Protect(dvrDir string, reasons map[string]string, now time.Time) error {
	if len(reasons) == 0 {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	held, err := loadLocked(dvrDir)
	if err != nil {
		return err
	}
	changed := false
	for name, reason := range reasons {
		if _, ok := held[name]; ok {
			continue
		}
		held[name] = Hold{Reason: reason, SinceUnix: now.Unix()}
		changed = true
	}
	if !changed {
		return nil
	}
	return writeLocked(dvrDir, held)
}

// Release removes the holds of names from dvrDir, or every hold when names is empty, and returns the released names.
func Release(dvrDir string, names []string) ([]string, error) {
	mu.Lock()
	defer mu.Unlock()
	held, err := loadLocked(dvrDir)
	if err != nil {
		return nil, err
	}
	var released []string
	if len(names) == 0 {
		for name := range held {
			released = append(released, name)
		}
	} else {
		for _, name := range names {
			if _, ok := held[name]; ok {
				released = append(released, name)
			}
		}
	}
	if len(released) == 0 {
		return nil, nil
	}
	for _, name := range released {
		delete(held, name)
	}
	sort.Strings(released)
	if len(held) == 0 {
		if err := os.Remove(filepath.Join(dvrDir, FileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return released, syncDir(dvrDir)
	}
	return released, writeLocked(dvrDir, held)
}

// writeLocked replaces the hold file atomically and durably: a crash leaves either the previous or the new set.
func writeLocked(dvrDir string, held map[string]Hold) error {
	data, err := json.MarshalIndent(holdFile{Segments: held}, "", "  ")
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
