// Package hostprofile carries the edge host profile from Helmsman to the
// host profile helper and the helper's result back.
//
// Helmsman runs without root and cannot change the host. It writes the
// profile Foghorn sends into a spool file in its state directory. The helper
// is the same binary installed root-owned by `frameworks edge provision`
// (`helmsman host-profile apply`), started by a systemd path unit whenever
// the spool changes and once at boot. It applies the profile and writes a
// status file in a root-owned directory that Helmsman reads and reports in
// every node report. Container edges use the same files: the spool sits in
// the state bind and the status directory is bind-mounted read-only.
package hostprofile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// spoolDirName and spoolFileName place the spool under Helmsman's state
	// directory; the edge role's path unit watches that file.
	spoolDirName  = "host-profile"
	spoolFileName = "desired.json"
	// DefaultStatusPath is where the helper writes its status, on native and
	// container edges alike.
	DefaultStatusPath = "/var/lib/frameworks/host-profile/status.json"
	// maxFileBytes bounds what the helper reads from the spool Helmsman's
	// account writes.
	maxFileBytes = 64 << 10
)

// SpoolPath is the spool file under a Helmsman state directory.
func SpoolPath(stateDir string) string {
	return filepath.Join(stateDir, spoolDirName, spoolFileName)
}

// Spool is the spool file: the profile Foghorn sent and the name the helper
// resolves to prove name resolution still works after a resolver restart.
type Spool struct {
	Profile          json.RawMessage `json:"profile"`
	ResolveCheckName string          `json:"resolve_check_name,omitempty"`
	WrittenAt        time.Time       `json:"written_at"`
}

// Helper results.
const (
	ResultIdle    = "idle"
	ResultApplied = "applied"
	ResultFailed  = "failed"
)

// HelperStatus is the status file the helper writes after every run.
type HelperStatus struct {
	HelperVersion     string    `json:"helper_version"`
	AppliedRevision   uint32    `json:"applied_revision"`
	AttemptedRevision uint32    `json:"attempted_revision"`
	Result            string    `json:"result"`
	Reason            string    `json:"reason,omitempty"`
	Detail            string    `json:"detail,omitempty"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func encodeSpool(profile *ipcpb.EdgeHostProfile, checkName string, now time.Time) ([]byte, error) {
	raw, err := protojson.Marshal(profile)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(Spool{Profile: raw, ResolveCheckName: checkName, WrittenAt: now.UTC()}, "", "  ")
}

func decodeSpool(data []byte) (*ipcpb.EdgeHostProfile, Spool, error) {
	var spool Spool
	if err := json.Unmarshal(data, &spool); err != nil {
		return nil, spool, fmt.Errorf("spool is not valid JSON: %w", err)
	}
	profile := &ipcpb.EdgeHostProfile{}
	if err := protojson.Unmarshal(spool.Profile, profile); err != nil {
		return nil, spool, fmt.Errorf("spool profile: %w", err)
	}
	return profile, spool, nil
}

// readBounded reads a regular file without following a symlink at its last
// component or under a symlinked parent, up to maxFileBytes. The helper reads
// the spool as root from a directory another account owns.
func readBounded(path string) ([]byte, error) {
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if !parent.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", filepath.Dir(path))
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxFileBytes)
	}
	return data, nil
}

func readSpool(path string) (*ipcpb.EdgeHostProfile, Spool, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, Spool{}, err
	}
	return decodeSpool(data)
}

func readHelperStatus(path string) (HelperStatus, error) {
	var status HelperStatus
	data, err := readBounded(path)
	if err != nil {
		return status, err
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return status, fmt.Errorf("status file is not valid JSON: %w", err)
	}
	return status, nil
}

// writeAtomic replaces path with data through a file in the same directory,
// so a reader sees the old or the new content, never a partial write.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(name, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func jsonIndent(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// readOptional returns a file's content and whether it existed.
func readOptional(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}
