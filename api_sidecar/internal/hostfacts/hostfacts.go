// Package hostfacts reads the host and MistServer controller facts Helmsman
// reports in its node report, so `frameworks cluster diagnose node` and
// `cluster doctor` can show them without SSH. Nothing here changes the host,
// and nothing read is a secret: of the controller's environment only
// MIST_ALLOWED_COMMANDS and MIST_CONFIGURED_* are kept.
package hostfacts

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Sources are where Collect reads from. Defaults reads the running host.
type Sources struct {
	ProcRoot string
	ShmPath  string
	// KernelVersion, LandlockABI and ShmSize read the kernel; their defaults
	// are Linux-only and report nothing elsewhere.
	KernelVersion func() string
	LandlockABI   func() int32
	ShmSize       func(path string) (uint64, error)
	// EdgeDomain returns the applied seed's edge domain and whether a seed
	// was applied.
	EdgeDomain func() (string, bool)
	// ControllerPath returns the path a controller process was started from.
	ControllerPath func(pidDir string) (string, error)
	// HelmsmanLookExe finds a program on Helmsman's own PATH.
	HelmsmanLookExe func(name string) (string, error)
	Now             func() time.Time
}

// Defaults reads the running host.
func Defaults(edgeDomain func() (string, bool)) Sources {
	return Sources{
		ProcRoot: "/proc", ShmPath: "/dev/shm",
		KernelVersion: kernelVersion, LandlockABI: landlockABI, ShmSize: shmSize,
		EdgeDomain: edgeDomain, ControllerPath: controllerPathFromExe,
		HelmsmanLookExe: exec.LookPath, Now: time.Now,
	}
}

// Collect reads every fact; a fact that cannot be read stays unset or empty.
func Collect(s Sources) *ipcpb.EdgeHostFacts {
	facts := &ipcpb.EdgeHostFacts{}
	if s.Now != nil {
		facts.CollectedAtUnix = s.Now().Unix()
	}
	if s.KernelVersion != nil {
		facts.KernelVersion = s.KernelVersion()
	}
	if s.LandlockABI != nil {
		facts.LandlockAbi = s.LandlockABI()
	}
	if s.ShmSize != nil && s.ShmPath != "" {
		if size, err := s.ShmSize(s.ShmPath); err == nil {
			facts.ShmSizeBytes = size
		}
	}
	if raw, err := os.ReadFile(filepath.Join(s.ProcRoot, "sys", "net", "mptcp", "enabled")); err == nil {
		enabled := strings.TrimSpace(string(raw)) == "1"
		facts.MptcpEnabled = &enabled
	}
	if s.EdgeDomain != nil {
		if domain, known := s.EdgeDomain(); known {
			has := strings.TrimSpace(domain) != ""
			facts.HasEdgeDomain = &has
		}
	}

	var controllerPATH string
	if pid, ok := mistControllerPID(s.ProcRoot); ok {
		pidDir := filepath.Join(s.ProcRoot, strconv.Itoa(pid))
		if status, err := os.ReadFile(filepath.Join(pidDir, "status")); err == nil {
			if value, found := statusField(string(status), "NoNewPrivs"); found {
				nnp := value == "1"
				facts.MistNoNewPrivileges = &nnp
			}
		}
		if environ, err := os.ReadFile(filepath.Join(pidDir, "environ")); err == nil {
			facts.MistEnvironmentRead = true
			facts.MistSandboxEnv = map[string]string{}
			for entry := range strings.SplitSeq(string(environ), "\x00") {
				name, value, ok := strings.Cut(entry, "=")
				if !ok {
					continue
				}
				switch {
				case name == "PATH":
					controllerPATH = value
				case name == "MIST_ALLOWED_COMMANDS", strings.HasPrefix(name, "MIST_CONFIGURED_"):
					facts.MistSandboxEnv[name] = value
				}
			}
		}
		facts.MistRunningControllerSha256 = fileSHA256(filepath.Join(pidDir, "exe"))
		if s.ControllerPath != nil {
			if installed, err := s.ControllerPath(pidDir); err == nil {
				facts.MistInstalledControllerSha256 = fileSHA256(installed)
			}
		}
	}
	if facts.MistEnvironmentRead {
		facts.FfmpegPath = lookPathIn("ffmpeg", controllerPATH)
	} else if s.HelmsmanLookExe != nil {
		if path, err := s.HelmsmanLookExe("ffmpeg"); err == nil {
			facts.FfmpegPath = path
		}
	}
	return facts
}

// mistControllerPID returns the lowest-numbered MistController whose parent
// is not a MistController: the controller, not one of its children.
func mistControllerPID(procRoot string) (int, bool) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, false
	}
	parents := map[int]int{}
	for _, entry := range entries {
		pid, convErr := strconv.Atoi(entry.Name())
		if convErr != nil {
			continue
		}
		comm, readErr := os.ReadFile(filepath.Join(procRoot, entry.Name(), "comm"))
		if readErr != nil || strings.TrimSpace(string(comm)) != "MistController" {
			continue
		}
		status, readErr := os.ReadFile(filepath.Join(procRoot, entry.Name(), "status"))
		if readErr != nil {
			continue
		}
		ppid := -1
		if value, found := statusField(string(status), "PPid"); found {
			if parsed, parseErr := strconv.Atoi(value); parseErr == nil {
				ppid = parsed
			}
		}
		parents[pid] = ppid
	}
	var roots []int
	for pid, ppid := range parents {
		if _, childOfController := parents[ppid]; !childOfController {
			roots = append(roots, pid)
		}
	}
	if len(roots) == 0 {
		return 0, false
	}
	return slices.Min(roots), true
}

func statusField(status, name string) (string, bool) {
	for line := range strings.SplitSeq(status, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok && key == name {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// controllerPathFromExe is the path /proc/<pid>/exe names, without the
// " (deleted)" the kernel appends when that file was replaced or removed.
func controllerPathFromExe(pidDir string) (string, error) {
	target, err := os.Readlink(filepath.Join(pidDir, "exe"))
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(target, " (deleted)"), nil
}

func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return ""
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// lookPathIn finds an executable regular file called name in a PATH value.
func lookPathIn(name, pathValue string) string {
	for dir := range strings.SplitSeq(pathValue, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}

// Collector caches the facts: reading two controller executables is too
// much work for every node report, and the facts change only with an update
// or a provision.
type Collector struct {
	sources  Sources
	interval time.Duration
	mu       sync.Mutex
	facts    *ipcpb.EdgeHostFacts
	at       time.Time
}

// NewCollector reads facts from sources at most once per interval.
func NewCollector(sources Sources, interval time.Duration) *Collector {
	return &Collector{sources: sources, interval: interval}
}

// Facts returns the cached facts, reading them again when they are older
// than the interval. A nil collector reports nothing.
func (c *Collector) Facts() *ipcpb.EdgeHostFacts {
	if c == nil {
		return nil
	}
	now := time.Now()
	if c.sources.Now != nil {
		now = c.sources.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.facts == nil || now.Sub(c.at) >= c.interval {
		c.facts, c.at = Collect(c.sources), now
	}
	return c.facts
}
