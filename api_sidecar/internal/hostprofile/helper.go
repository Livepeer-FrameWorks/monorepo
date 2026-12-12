package hostprofile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"
)

// Files the helper owns. The resolver drop-in has the name and content the
// node_tuning role writes, so a provisioning run and the helper agree. The
// sysctl drop-in sorts after node_tuning's 90/91 files, so its values win at
// boot; node_tuning's verify skips keys a later drop-in sets. The kernel's
// reserved-port list is replaced whole by every write, so the helper reserves
// the ports node_tuning's baseline drop-in reserves (a mesh host's WireGuard
// port) along with the profile's; frameworks-host-profile.path runs the helper
// again whenever node_tuning rewrites that file.
const (
	SysctlDropIn     = "/etc/sysctl.d/92-frameworks-edge-host-profile.conf"
	NodeTuningDropIn = "/etc/sysctl.d/90-frameworks-baseline.conf"
	ResolverDropIn   = "/etc/systemd/resolved.conf.d/70-frameworks-unicast.conf"
	resolverDropInV  = "[Resolve]\nLLMNR=no\nMulticastDNS=no\n"
	portRangeProc    = "/proc/sys/net/ipv4/ip_local_port_range"
	reservedPortProc = "/proc/sys/net/ipv4/ip_local_reserved_ports"
)

// Multicast name resolution ports: mDNS and LLMNR.
const (
	mdnsPort  = 5353
	llmnrPort = 5355
)

// Host is what the helper touches. Root prefixes every file path, so tests
// run the helper against a directory; on an edge it is empty.
type Host struct {
	Root string
	// Run runs a command and returns its error.
	Run func(ctx context.Context, name string, args ...string) error
	// Lookup resolves a name through the host's resolver.
	Lookup func(ctx context.Context, name string) error
	Sleep  func(time.Duration)
	Now    func() time.Time
	// ResolverSettle bounds the wait for systemd-resolved and for name
	// resolution after a restart.
	ResolverSettle time.Duration
}

// SystemHost is the helper's view of the real host.
func SystemHost() Host {
	return Host{
		Run: func(ctx context.Context, name string, args ...string) error {
			out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return nil
		},
		Lookup: func(ctx context.Context, name string) error {
			resolver := &net.Resolver{PreferGo: true}
			_, err := resolver.LookupHost(ctx, name)
			return err
		},
		Sleep:          time.Sleep,
		Now:            time.Now,
		ResolverSettle: 15 * time.Second,
	}
}

func (h Host) path(p string) string { return filepath.Join(h.Root, p) }

// applyError carries a typed reason with its detail.
type applyError struct {
	reason string
	detail string
}

func (e *applyError) Error() string { return e.reason + ": " + e.detail }

func failure(reason, format string, args ...any) error {
	return &applyError{reason: reason, detail: fmt.Sprintf(format, args...)}
}

// maxApplyPasses bounds how often one run follows a spool that changed while
// it applied: systemd drops a start request for a unit that is already
// starting.
const maxApplyPasses = 3

// Apply applies the spooled profile and writes the status file. It returns
// the status it wrote. A failure leaves the host on the previously applied
// profile.
func Apply(ctx context.Context, h Host, spoolPath, statusPath string) (HelperStatus, error) {
	var status HelperStatus
	for range maxApplyPasses {
		applied, revision, err := applyOnce(ctx, h, spoolPath, statusPath)
		status = applied
		if err != nil {
			return status, err
		}
		// Another pass runs only for a spool Helmsman replaced during this
		// one; a spool that cannot be read now is the next run's result.
		profile, _, readErr := readSpool(spoolPath)
		if readErr != nil {
			return status, nil //nolint:nilerr // this pass's status is already written
		}
		if profile.GetRevision() == revision {
			return status, nil
		}
	}
	return status, nil
}

func applyOnce(ctx context.Context, h Host, spoolPath, statusPath string) (HelperStatus, uint32, error) {
	previous, err := readHelperStatus(statusPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		previous = HelperStatus{}
	}
	status := HelperStatus{
		HelperVersion:     version.Version,
		AppliedRevision:   previous.AppliedRevision,
		AttemptedRevision: previous.AttemptedRevision,
		UpdatedAt:         h.Now().UTC(),
	}
	profile, spool, err := readSpool(spoolPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		status.Result = ResultIdle
		status.Detail = "no host profile received from Foghorn yet"
		return status, 0, writeStatus(statusPath, status)
	case err != nil:
		status.Result, status.Reason, status.Detail = ResultFailed, "invalid_spool", err.Error()
		return status, 0, writeStatus(statusPath, status)
	}
	revision := profile.GetRevision()
	status.AttemptedRevision = revision
	if err := edgehostprofile.Validate(profile); err != nil {
		status.Result, status.Reason, status.Detail = ResultFailed, "invalid_profile", err.Error()
		return status, revision, writeStatus(statusPath, status)
	}
	if revision < previous.AppliedRevision {
		status.Result, status.Reason = ResultFailed, "older_revision"
		status.Detail = fmt.Sprintf("revision %d is older than the applied revision %d; the host keeps %d", revision, previous.AppliedRevision, previous.AppliedRevision)
		return status, revision, writeStatus(statusPath, status)
	}
	if err := applyProfile(ctx, h, profile, spool.ResolveCheckName); err != nil {
		status.Result = ResultFailed
		var typed *applyError
		if errors.As(err, &typed) {
			status.Reason, status.Detail = typed.reason, typed.detail
		} else {
			status.Reason, status.Detail = "apply_failed", err.Error()
		}
		return status, revision, writeStatus(statusPath, status)
	}
	status.Result = ResultApplied
	status.AppliedRevision = revision
	status.Detail = fmt.Sprintf("revision %d applied", revision)
	return status, revision, writeStatus(statusPath, status)
}

func writeStatus(path string, status HelperStatus) error {
	data, err := jsonIndent(status)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeAtomic(path, data, 0o644)
}

func applyProfile(ctx context.Context, h Host, profile *ipcpb.EdgeHostProfile, checkName string) error {
	if err := applySysctl(h, profile); err != nil {
		return err
	}
	if profile.GetDisableMulticastResolution() {
		if err := applyResolver(ctx, h, checkName); err != nil {
			return err
		}
	}
	return nil
}

// sysctlDropIn renders the helper's sysctl drop-in.
func sysctlDropIn(profile *ipcpb.EdgeHostProfile, reserved []uint32) string {
	return fmt.Sprintf("# Written by the FrameWorks edge host profile helper (revision %d). Edits are overwritten.\n"+
		"net.ipv4.ip_local_port_range = %d %d\n"+
		"net.ipv4.ip_local_reserved_ports = %s\n",
		profile.GetRevision(), profile.GetLocalPortRangeLow(), profile.GetLocalPortRangeHigh(), reservedPortsValue(reserved))
}

// reservedPorts is the profile's reserved ports joined with the ones
// node_tuning's baseline drop-in reserves, ascending.
func reservedPorts(h Host, profile *ipcpb.EdgeHostProfile) ([]uint32, error) {
	ports := slices.Clone(profile.GetReservedPorts())
	text, exists, err := readOptional(h.path(NodeTuningDropIn))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", NodeTuningDropIn, err)
	}
	if exists {
		for line := range strings.SplitSeq(text, "\n") {
			key, value, ok := strings.Cut(line, "=")
			if !ok || strings.TrimSpace(key) != "net.ipv4.ip_local_reserved_ports" {
				continue
			}
			tuned, err := parseReservedPorts(value)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", NodeTuningDropIn, err)
			}
			ports = append(ports, tuned...)
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

func reservedPortsValue(ports []uint32) string {
	parts := make([]string, 0, len(ports))
	for _, port := range ports {
		parts = append(parts, strconv.FormatUint(uint64(port), 10))
	}
	return strings.Join(parts, ",")
}

// applySysctl writes the drop-in for boot and the running kernel values. A
// source-port range and reservation change in place: established sockets
// keep their ports, new automatic ports follow the new values. On any
// failure the previous file and values are put back.
func applySysctl(h Host, profile *ipcpb.EdgeHostProfile) error {
	dropIn := h.path(SysctlDropIn)
	rangePath, reservedPath := h.path(portRangeProc), h.path(reservedPortProc)
	reserved, err := reservedPorts(h, profile)
	if err != nil {
		return failure("sysctl_failed", "%v", err)
	}
	prevFile, prevFileExists, err := readOptional(dropIn)
	if err != nil {
		return failure("sysctl_failed", "read %s: %v", SysctlDropIn, err)
	}
	prevRange, err := os.ReadFile(rangePath)
	if err != nil {
		return failure("sysctl_failed", "read %s: %v", portRangeProc, err)
	}
	prevReserved, err := os.ReadFile(reservedPath)
	if err != nil {
		return failure("sysctl_failed", "read %s: %v", reservedPortProc, err)
	}
	restore := func(cause error) error {
		errs := []error{restoreValue(reservedPath, prevReserved), restoreValue(rangePath, prevRange), restoreFile(dropIn, prevFile, prevFileExists)}
		if err := errors.Join(errs...); err != nil {
			return failure("sysctl_failed", "%v; restoring the previous source-port settings failed too: %v", cause, err)
		}
		return failure("sysctl_failed", "%v; previous source-port settings restored", cause)
	}
	want := sysctlDropIn(profile, reserved)
	if prevFile != want {
		if err := os.MkdirAll(filepath.Dir(dropIn), 0o755); err != nil {
			return failure("sysctl_failed", "create %s: %v", filepath.Dir(SysctlDropIn), err)
		}
		if err := writeAtomic(dropIn, []byte(want), 0o644); err != nil {
			return restore(fmt.Errorf("write %s: %w", SysctlDropIn, err))
		}
	}
	if err := os.WriteFile(reservedPath, []byte(reservedPortsValue(reserved)+"\n"), 0o644); err != nil {
		return restore(fmt.Errorf("write %s: %w", reservedPortProc, err))
	}
	if err := os.WriteFile(rangePath, fmt.Appendf(nil, "%d %d\n", profile.GetLocalPortRangeLow(), profile.GetLocalPortRangeHigh()), 0o644); err != nil {
		return restore(fmt.Errorf("write %s: %w", portRangeProc, err))
	}
	if err := verifySysctl(rangePath, reservedPath, profile, reserved); err != nil {
		return restore(err)
	}
	return nil
}

func verifySysctl(rangePath, reservedPath string, profile *ipcpb.EdgeHostProfile, reserved []uint32) error {
	rangeText, err := os.ReadFile(rangePath)
	if err != nil {
		return fmt.Errorf("read back %s: %w", portRangeProc, err)
	}
	fields := strings.Fields(string(rangeText))
	if len(fields) != 2 || fields[0] != strconv.FormatUint(uint64(profile.GetLocalPortRangeLow()), 10) || fields[1] != strconv.FormatUint(uint64(profile.GetLocalPortRangeHigh()), 10) {
		return fmt.Errorf("%s reads %q after the write, want %d %d", portRangeProc, strings.TrimSpace(string(rangeText)), profile.GetLocalPortRangeLow(), profile.GetLocalPortRangeHigh())
	}
	reservedText, err := os.ReadFile(reservedPath)
	if err != nil {
		return fmt.Errorf("read back %s: %w", reservedPortProc, err)
	}
	got, err := parseReservedPorts(string(reservedText))
	if err != nil {
		return fmt.Errorf("read back %s: %w", reservedPortProc, err)
	}
	if !slices.Equal(got, reserved) {
		return fmt.Errorf("%s reads %q after the write, want %s", reservedPortProc, strings.TrimSpace(string(reservedText)), reservedPortsValue(reserved))
	}
	return nil
}

// parseReservedPorts expands the kernel's list ("80,443,8000-8002") into
// ascending ports.
func parseReservedPorts(text string) ([]uint32, error) {
	var out []uint32
	for part := range strings.SplitSeq(strings.TrimSpace(text), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lowText, highText, isRange := strings.Cut(part, "-")
		low, err := strconv.ParseUint(lowText, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("reserved port %q: %w", part, err)
		}
		high := low
		if isRange {
			if high, err = strconv.ParseUint(highText, 10, 16); err != nil {
				return nil, fmt.Errorf("reserved port %q: %w", part, err)
			}
		}
		for port := low; port <= high; port++ {
			out = append(out, uint32(port))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// applyResolver turns systemd-resolved's multicast name resolution off. The
// drop-in alone changes nothing until resolved restarts, so a restart follows
// when the drop-in changed or a multicast listener is still bound. Name
// resolution is checked before the restart (a failure then postpones it) and
// after it (a failure restores the previous drop-in and restarts again). An
// inactive resolver gets the drop-in for its next start and no restart.
func applyResolver(ctx context.Context, h Host, checkName string) error {
	dropIn := h.path(ResolverDropIn)
	prev, prevExists, err := readOptional(dropIn)
	if err != nil {
		return failure("resolver_failed", "read %s: %v", ResolverDropIn, err)
	}
	changed := prev != resolverDropInV
	if changed {
		if mkErr := os.MkdirAll(filepath.Dir(dropIn), 0o755); mkErr != nil {
			return failure("resolver_failed", "create %s: %v", filepath.Dir(ResolverDropIn), mkErr)
		}
		if writeErr := writeAtomic(dropIn, []byte(resolverDropInV), 0o644); writeErr != nil {
			return failure("resolver_failed", "write %s: %v", ResolverDropIn, writeErr)
		}
	}
	if !resolverActive(ctx, h) {
		return nil
	}
	bound, err := multicastPortsBound(h)
	if err != nil {
		return failure("resolver_failed", "read bound sockets: %v", err)
	}
	if !changed && len(bound) == 0 {
		return nil
	}
	if checkName != "" {
		if lookupErr := h.Lookup(ctx, checkName); lookupErr != nil {
			var restoreErr error
			if changed {
				restoreErr = restoreFile(dropIn, prev, prevExists)
			}
			if restoreErr != nil {
				return failure("resolution_failed", "name resolution of %s fails before the resolver restart (%v); restoring %s failed: %v", checkName, lookupErr, ResolverDropIn, restoreErr)
			}
			return failure("resolution_failed", "name resolution of %s fails before the resolver restart (%v); the restart waits for a later run", checkName, lookupErr)
		}
	}
	if restartErr := restartResolver(ctx, h, checkName); restartErr != nil {
		if restoreErr := restoreFile(dropIn, prev, prevExists); restoreErr != nil {
			return failure("resolution_failed", "%v; restoring %s failed: %v", restartErr, ResolverDropIn, restoreErr)
		}
		if again := h.Run(ctx, "systemctl", "restart", "systemd-resolved"); again != nil {
			return failure("resolution_failed", "%v; previous resolver policy restored, but its restart failed too: %v", restartErr, again)
		}
		return failure("resolution_failed", "%v; previous resolver policy restored", restartErr)
	}
	bound, err = multicastPortsBound(h)
	if err != nil {
		return failure("resolver_failed", "read bound sockets after the restart: %v", err)
	}
	if len(bound) > 0 {
		return failure("listener_still_bound", "port(s) %s still bound after systemd-resolved restarted with LLMNR and MulticastDNS off; another responder (such as avahi-daemon) holds them", joinPorts(bound))
	}
	return nil
}

// restoreValue writes a kernel value back only when it differs from the
// previous one, so a value the kernel refused to change needs no write.
func restoreValue(path string, prev []byte) error {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, prev) {
		return nil
	}
	return os.WriteFile(path, prev, 0o644)
}

// restoreFile puts back a file's previous content, or removes it when there
// was none.
func restoreFile(path, prev string, existed bool) error {
	if existed {
		return writeAtomic(path, []byte(prev), 0o644)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func resolverActive(ctx context.Context, h Host) bool {
	return h.Run(ctx, "systemctl", "is-active", "--quiet", "systemd-resolved") == nil
}

// restartResolver restarts systemd-resolved and waits until it is active and,
// with a check name, resolves it.
func restartResolver(ctx context.Context, h Host, checkName string) error {
	if err := h.Run(ctx, "systemctl", "restart", "systemd-resolved"); err != nil {
		return fmt.Errorf("restart systemd-resolved: %w", err)
	}
	deadline := h.Now().Add(h.ResolverSettle)
	var last error
	for {
		switch {
		case !resolverActive(ctx, h):
			last = errors.New("systemd-resolved is not active after its restart")
		case checkName == "":
			return nil
		default:
			if last = h.Lookup(ctx, checkName); last == nil {
				return nil
			}
			last = fmt.Errorf("name resolution of %s fails after the resolver restart: %w", checkName, last)
		}
		if !h.Now().Before(deadline) || ctx.Err() != nil {
			return last
		}
		h.Sleep(500 * time.Millisecond)
	}
}

// multicastPortsBound returns the multicast name resolution ports a socket
// holds: any bound UDP socket, or a listening TCP socket, on any address.
func multicastPortsBound(h Host) ([]int, error) {
	found := map[int]bool{}
	for _, file := range []struct {
		path      string
		listening bool
	}{
		{"/proc/net/udp", false}, {"/proc/net/udp6", false},
		{"/proc/net/tcp", true}, {"/proc/net/tcp6", true},
	} {
		data, err := os.ReadFile(h.path(file.path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, port := range procNetLocalPorts(string(data), file.listening) {
			if port == mdnsPort || port == llmnrPort {
				found[port] = true
			}
		}
	}
	out := make([]int, 0, len(found))
	for port := range found {
		out = append(out, port)
	}
	slices.Sort(out)
	return out, nil
}

// procNetLocalPorts reads the local ports of /proc/net/{tcp,udp}[6]. With
// listening, only sockets in the LISTEN state (0A) count.
func procNetLocalPorts(text string, listening bool) []int {
	var ports []int
	for i, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if i == 0 || len(fields) < 4 {
			continue
		}
		_, portHex, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		if listening && fields[3] != "0A" {
			continue
		}
		port, err := strconv.ParseUint(portHex, 16, 16)
		if err != nil {
			continue
		}
		ports = append(ports, int(port))
	}
	return ports
}

func joinPorts(ports []int) string {
	parts := make([]string, 0, len(ports))
	for _, port := range ports {
		parts = append(parts, strconv.Itoa(port))
	}
	return strings.Join(parts, ", ")
}
