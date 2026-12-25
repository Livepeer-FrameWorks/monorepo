// Package remoteaccess opens SSH local-forward tunnels to service hosts and
// returns gRPC dial endpoints scoped to a single provisioning phase. Callers
// open one Session, fetch Endpoints by service name, and Close the session
// when finalization is done. One tunnel is opened per unique service host,
// reused across services that live on the same host.
//
// This exists so cluster-provisioning code stops scattering ad-hoc SSH tunnel
// or address-resolution logic at every gRPC call site. Callers ask the session
// "give me an endpoint for purser" and dial it; the session owns the tunnel
// lifecycle and the TLS server-name policy.
package remoteaccess

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

// Endpoint is the dial address callers feed into a gRPC client. DialAddr is a
// loopback address served by the SSH local-forward. ServerName is populated only
// for TLS callers that verify against the service certificate name.
type Endpoint struct {
	DialAddr   string
	ServerName string
	Insecure   bool
}

// Options configures a Session.
type Options struct {
	// Manifest is the cluster manifest used to resolve service hosts and ports.
	Manifest *inventory.Manifest
	// SSHKeyPath is the operator's SSH key, mirroring the --ssh-key CLI flag.
	// Empty falls back to ssh-agent and ~/.ssh defaults.
	SSHKeyPath string
	// AllowInsecure marks tunneled endpoints as plaintext/insecure for callers.
	// The tunnel is still opened; this only controls the gRPC client transport.
	AllowInsecure bool
	// SSHTimeout bounds resolution + dial steps. Default 10s.
	SSHTimeout time.Duration
	// ReadyTimeout bounds the post-spawn TCP probe on each tunnel.
	// Default 5s.
	ReadyTimeout time.Duration
}

// ServiceTarget describes how to reach a single service. Callers identify
// the service by name and supply a default gRPC port; per-service overrides
// in the manifest still win.
type ServiceTarget struct {
	// Name is the service name as used in manifest.Services (e.g. "quartermaster").
	Name string
	// DefaultGRPCPort is used when manifest.Services[Name].GRPCPort is unset.
	DefaultGRPCPort int
	// ServerName overrides the TLS server name, which otherwise is
	// "<Name>.internal". Per-cell entries (foghorn-eu) carry the leaf
	// certificate of their deploy type (foghorn.internal).
	ServerName string
}

// Session holds one or more tunnels for the duration of a provisioning phase.
// Endpoints are cached: repeated calls for the same service return the same
// loopback address.
type Session struct {
	manifest      *inventory.Manifest
	sshKey        string
	allowInsecure bool
	sshTimeout    time.Duration
	readyTimeout  time.Duration

	mu        sync.Mutex
	tunnels   map[string]*ssh.Tunnel // keyed by hostKey
	endpoints map[string]Endpoint    // keyed by service name

	// openTunnel is the seam tests replace to avoid spawning real ssh.
	openTunnel func(ctx context.Context, opts ssh.LocalForwardOptions) (*ssh.Tunnel, error)
}

// OpenSession constructs a Session. It does not open any tunnels eagerly;
// tunnels are created lazily on the first Endpoint call per service host.
func OpenSession(opts Options) (*Session, error) {
	if opts.Manifest == nil {
		return nil, errors.New("remoteaccess: Manifest is required")
	}
	sshTimeout := opts.SSHTimeout
	if sshTimeout <= 0 {
		sshTimeout = 10 * time.Second
	}
	readyTimeout := opts.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = 5 * time.Second
	}
	return &Session{
		manifest:      opts.Manifest,
		sshKey:        opts.SSHKeyPath,
		allowInsecure: opts.AllowInsecure,
		sshTimeout:    sshTimeout,
		readyTimeout:  readyTimeout,
		tunnels:       make(map[string]*ssh.Tunnel),
		endpoints:     make(map[string]Endpoint),
		openTunnel:    ssh.LocalForward,
	}, nil
}

// Endpoint resolves a service-name → dialable loopback endpoint. The tunnel
// for the underlying host is opened lazily on first request and reused across
// subsequent services on the same host.
func (s *Session) Endpoint(ctx context.Context, target ServiceTarget) (Endpoint, error) {
	if s == nil {
		return Endpoint{}, errors.New("remoteaccess: nil Session")
	}
	if target.Name == "" {
		return Endpoint{}, errors.New("remoteaccess: ServiceTarget.Name is required")
	}

	s.mu.Lock()
	if ep, ok := s.endpoints[target.Name]; ok {
		s.mu.Unlock()
		return ep, nil
	}
	s.mu.Unlock()

	hostKeys, remotePort, serverName, err := s.resolveTarget(target)
	if err != nil {
		return Endpoint{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Re-check after acquiring the write lock.
	if ep, ok := s.endpoints[target.Name]; ok {
		return ep, nil
	}

	// Every host of a multi-host service runs a full replica, so the first
	// host whose tunnel opens serves the endpoint.
	var tun *ssh.Tunnel
	var tunnelErrs []error
	for _, hostKey := range hostKeys {
		t, terr := s.tunnelLocked(ctx, hostKey, remotePort)
		if terr != nil {
			tunnelErrs = append(tunnelErrs, terr)
			continue
		}
		tun = t
		break
	}
	if tun == nil {
		return Endpoint{}, errors.Join(tunnelErrs...)
	}

	if s.allowInsecure {
		serverName = ""
	}
	ep := Endpoint{
		DialAddr:   tun.LocalAddr,
		ServerName: serverName,
		Insecure:   s.allowInsecure,
	}
	s.endpoints[target.Name] = ep
	return ep, nil
}

// tunnelLocked returns the session's tunnel to hostKey:remotePort, opening it
// on first use. The caller holds s.mu.
func (s *Session) tunnelLocked(ctx context.Context, hostKey string, remotePort int) (*ssh.Tunnel, error) {
	key := hostKey
	if tun, ok := s.tunnels[hostKey]; ok {
		if tun.RemotePort == remotePort {
			return tun, nil
		}
		// Two services on the same host but different remote ports require
		// distinct tunnels, keyed by host:port.
		key = fmt.Sprintf("%s:%d", hostKey, remotePort)
		if tun, ok := s.tunnels[key]; ok {
			return tun, nil
		}
	}
	tun, err := s.dialHost(ctx, hostKey, remotePort)
	if err != nil {
		return nil, err
	}
	s.tunnels[key] = tun
	return tun, nil
}

// Close tears down every tunnel opened by the session. Safe to call multiple
// times.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	tunnels := s.tunnels
	s.tunnels = make(map[string]*ssh.Tunnel)
	s.endpoints = make(map[string]Endpoint)
	s.mu.Unlock()

	var errs []error
	for _, t := range tunnels {
		if err := t.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// resolveTarget extracts (host, port, serverName) from the manifest for the
// requested service. ServerName is the internal service DNS name because
// privateer/navigator issue service leaf certs for <service>.internal.
func (s *Session) resolveTarget(t ServiceTarget) (hostKeys []string, remotePort int, serverName string, err error) {
	svc, ok := s.manifest.Services[t.Name]
	if !ok {
		return nil, 0, "", fmt.Errorf("remoteaccess: service %q not in manifest", t.Name)
	}
	hostKeys = svc.Hosts
	if len(hostKeys) == 0 && svc.Host != "" {
		hostKeys = []string{svc.Host}
	}
	if len(hostKeys) == 0 {
		return nil, 0, "", fmt.Errorf("remoteaccess: service %q has no host", t.Name)
	}
	for _, hostKey := range hostKeys {
		if _, ok := s.manifest.GetHost(hostKey); !ok {
			return nil, 0, "", fmt.Errorf("remoteaccess: service %q host %q not in manifest", t.Name, hostKey)
		}
	}

	remotePort = t.DefaultGRPCPort
	if svc.GRPCPort != 0 {
		remotePort = svc.GRPCPort
	}
	if remotePort <= 0 {
		return nil, 0, "", fmt.Errorf("remoteaccess: service %q has no gRPC port (default %d)", t.Name, t.DefaultGRPCPort)
	}

	serverName = t.ServerName
	if serverName == "" {
		serverName = fmt.Sprintf("%s.internal", t.Name)
	}
	return hostKeys, remotePort, serverName, nil
}

// dialHost opens an SSH local-forward to the given host's loopback at remotePort.
func (s *Session) dialHost(ctx context.Context, hostKey string, remotePort int) (*ssh.Tunnel, error) {
	host, ok := s.manifest.GetHost(hostKey)
	if !ok {
		return nil, fmt.Errorf("remoteaccess: host %q not in manifest", hostKey)
	}
	if host.ExternalIP == "" {
		return nil, fmt.Errorf("remoteaccess: host %q has no external_ip", hostKey)
	}

	cfg := &ssh.ConnectionConfig{
		Address:  host.ExternalIP,
		User:     host.User,
		KeyPath:  s.sshKey,
		HostName: hostKey,
		Timeout:  s.sshTimeout,
	}
	// The session caches the tunnel for every later caller and tears it down
	// in Close, so its forwarder must not end with the request that opened
	// it. ReadyTimeout still bounds the wait for it to come up.
	tun, err := s.openTunnel(context.WithoutCancel(ctx), ssh.LocalForwardOptions{
		Config:       cfg,
		RemoteHost:   "127.0.0.1",
		RemotePort:   remotePort,
		ReadyTimeout: s.readyTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("remoteaccess: open tunnel to %q: %w", hostKey, err)
	}
	return tun, nil
}
