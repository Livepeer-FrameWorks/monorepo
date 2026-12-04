package provisioner

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/system"
)

// BaseProvisioner provides common functionality for all provisioners
type BaseProvisioner struct {
	name        string
	sshPool     *ssh.Pool
	distroMu    sync.Mutex
	distroCache map[string]string
}

// NewBaseProvisioner creates a new base provisioner
func NewBaseProvisioner(name string, pool *ssh.Pool) *BaseProvisioner {
	if pool == nil {
		pool = ssh.NewPool(30*time.Second, "")
	}

	return &BaseProvisioner{
		name:        name,
		sshPool:     pool,
		distroCache: make(map[string]string),
	}
}

// GetName returns the provisioner name
func (b *BaseProvisioner) GetName() string {
	return b.name
}

// GetRunner returns an SSH runner for a host
func (b *BaseProvisioner) GetRunner(host inventory.Host) (ssh.Runner, error) {
	// Use local runner for localhost
	if host.ExternalIP == "127.0.0.1" || host.ExternalIP == "localhost" {
		return ssh.NewLocalRunner(""), nil
	}

	sshConfig := &ssh.ConnectionConfig{
		Address:  host.ExternalIP,
		Port:     22,
		User:     host.User,
		HostName: host.Name,
		Timeout:  10 * time.Second,
	}

	return b.sshPool.Get(sshConfig)
}

// RunCommand executes a command on a host
func (b *BaseProvisioner) RunCommand(ctx context.Context, host inventory.Host, command string) (*ssh.CommandResult, error) {
	runner, err := b.GetRunner(host)
	if err != nil {
		return nil, fmt.Errorf("failed to get runner: %w", err)
	}

	return runner.Run(ctx, command)
}

// CheckExists checks if a service exists using detector
func (b *BaseProvisioner) CheckExists(ctx context.Context, host inventory.Host, serviceName string) (*detect.ServiceState, error) {
	detector := detect.NewDetector(b.sshPool, host)
	return detector.Detect(ctx, serviceName)
}

// WaitForService waits for a service to become available
func (b *BaseProvisioner) WaitForService(ctx context.Context, host inventory.Host, serviceName string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for %s to become available", serviceName)

		case <-ticker.C:
			state, err := b.CheckExists(ctx, host, serviceName)
			if err != nil {
				continue
			}

			if state.Exists && state.Running {
				return nil
			}
		}
	}
}

// ExecuteScript uploads and runs a shell script
func (b *BaseProvisioner) ExecuteScript(ctx context.Context, host inventory.Host, script string) (*ssh.CommandResult, error) {
	runner, err := b.GetRunner(host)
	if err != nil {
		return nil, fmt.Errorf("failed to get runner: %w", err)
	}

	return runner.RunScript(ctx, script)
}

// UploadFile uploads a file to a host
func (b *BaseProvisioner) UploadFile(ctx context.Context, host inventory.Host, opts ssh.UploadOptions) error {
	runner, err := b.GetRunner(host)
	if err != nil {
		return fmt.Errorf("failed to get runner: %w", err)
	}

	return runner.Upload(ctx, opts)
}

// DetectRemoteArch detects the remote host's OS and architecture via SSH.
// For localhost, returns the local runtime values.
func (b *BaseProvisioner) DetectRemoteArch(ctx context.Context, host inventory.Host) (osName, goArch string, err error) {
	if host.ExternalIP == "127.0.0.1" || host.ExternalIP == "localhost" || host.ExternalIP == "" {
		return runtime.GOOS, runtime.GOARCH, nil
	}
	return remoteArchs.resolve(remoteArchKey{address: host.ExternalIP, user: host.User}, func() (string, string, error) {
		result, err := b.RunCommand(ctx, host, "uname -sm")
		if err != nil {
			return "", "", fmt.Errorf("failed to detect remote architecture: %w", err)
		}
		if result.ExitCode != 0 {
			return "", "", fmt.Errorf("uname failed: %s", result.Stderr)
		}
		return ParseUnameOutput(result.Stdout)
	})
}

// remoteArchKey names one host as SSH reaches it.
type remoteArchKey struct {
	address string
	user    string
}

// remoteArchCache remembers each host's OS and architecture for the life of
// the process: neither changes while a command runs, every role render asks
// for them, and a release creates an SSH pool per stage. A failed probe is not
// remembered. Concurrent first requests for one host share a single probe.
type remoteArchCache struct {
	mu      sync.Mutex
	entries map[remoteArchKey]*remoteArchEntry
}

type remoteArchEntry struct {
	mu       sync.Mutex
	resolved bool
	osName   string
	goArch   string
}

var remoteArchs = &remoteArchCache{}

func (c *remoteArchCache) resolve(key remoteArchKey, probe func() (string, string, error)) (string, string, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[remoteArchKey]*remoteArchEntry{}
	}
	entry := c.entries[key]
	if entry == nil {
		entry = &remoteArchEntry{}
		c.entries[key] = entry
	}
	c.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.resolved {
		return entry.osName, entry.goArch, nil
	}
	osName, goArch, err := probe()
	if err != nil {
		return "", "", err
	}
	entry.osName, entry.goArch, entry.resolved = osName, goArch, true
	return osName, goArch, nil
}

// ParseUnameOutput converts `uname -sm` output (e.g. "Linux x86_64") to Go GOOS/GOARCH values.
func ParseUnameOutput(output string) (osName, goArch string, err error) {
	parts := strings.Fields(strings.TrimSpace(output))
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected uname output: %q", output)
	}
	osName = strings.ToLower(parts[0])
	switch parts[1] {
	case "x86_64":
		goArch = "amd64"
	case "aarch64", "arm64":
		goArch = "arm64"
	case "armv7l":
		goArch = "arm"
	default:
		goArch = parts[1]
	}
	return osName, goArch, nil
}

// DetectDistroFamily classifies the target host into a package-manager family.
func (b *BaseProvisioner) DetectDistroFamily(ctx context.Context, host inventory.Host) (string, error) {
	cacheKey := host.ExternalIP
	if cacheKey == "" || cacheKey == "127.0.0.1" || cacheKey == "localhost" {
		cacheKey = "localhost"
	}

	b.distroMu.Lock()
	if family, ok := b.distroCache[cacheKey]; ok && family != "" {
		b.distroMu.Unlock()
		return family, nil
	}
	b.distroMu.Unlock()

	var raw string
	if cacheKey == "localhost" {
		content, err := os.ReadFile("/etc/os-release")
		if err != nil {
			return "", fmt.Errorf("read local /etc/os-release: %w", err)
		}
		raw = string(content)
	} else {
		result, err := b.RunCommand(ctx, host, "cat /etc/os-release")
		if err != nil {
			return "", fmt.Errorf("read remote /etc/os-release: %w", err)
		}
		if result.ExitCode != 0 {
			return "", fmt.Errorf("cat /etc/os-release failed: %s", strings.TrimSpace(result.Stderr))
		}
		raw = result.Stdout
	}

	family := parseDistroFamily(raw)
	if family == "unknown" {
		return "", fmt.Errorf("unsupported linux distribution")
	}

	b.distroMu.Lock()
	b.distroCache[cacheKey] = family
	b.distroMu.Unlock()
	return family, nil
}

func parseDistroFamily(osRelease string) string {
	var id, idLike string
	for _, line := range strings.Split(osRelease, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ID="):
			id = strings.Trim(strings.TrimPrefix(line, "ID="), `"`)
		case strings.HasPrefix(line, "ID_LIKE="):
			idLike = strings.Trim(strings.TrimPrefix(line, "ID_LIKE="), `"`)
		}
	}

	candidates := strings.Fields(strings.ToLower(strings.TrimSpace(id + " " + idLike)))
	for _, candidate := range candidates {
		switch candidate {
		case "ubuntu", "debian":
			return "debian"
		case "rhel", "centos", "fedora", "rocky", "alma", "amzn":
			return "rhel"
		case "arch", "manjaro", "endeavouros":
			return "arch"
		case "alpine":
			return "alpine"
		}
	}

	return "unknown"
}

// cleanupAttempts lists the stop commands Cleanup tries in order until one
// succeeds.
func cleanupAttempts(mode, serviceName string) []string {
	dockerAttempts := []string{
		system.DockerCommand(fmt.Sprintf("compose stop %s", serviceName)),
		system.DockerCommand(fmt.Sprintf("stop frameworks-%s", serviceName)),
		system.DockerCommand(fmt.Sprintf("rm -f frameworks-%s", serviceName)),
	}
	systemdAttempts := []string{
		fmt.Sprintf("systemctl stop frameworks-%s", serviceName),
		fmt.Sprintf("systemctl kill frameworks-%s", serviceName),
	}
	switch mode {
	case "docker":
		return dockerAttempts
	case "native":
		return systemdAttempts
	default:
		return append(dockerAttempts, systemdAttempts...)
	}
}

// Cleanup stops a service for rollback. Default implementation tries docker/systemd stop.
func (b *BaseProvisioner) Cleanup(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	attempts := cleanupAttempts(config.Mode, b.name)

	var errMessages []string
	for _, cmd := range attempts {
		result, err := b.RunCommand(ctx, host, cmd)
		if err == nil && result.ExitCode == 0 {
			return nil
		}
		if err != nil {
			errMessages = append(errMessages, fmt.Sprintf("%s: %v", cmd, err))
		} else if result != nil && result.ExitCode != 0 {
			errMessages = append(errMessages, fmt.Sprintf("%s: %s", cmd, result.Stderr))
		}
	}

	return fmt.Errorf("cleanup failed for %s: %s", b.name, strings.Join(errMessages, "; "))
}
