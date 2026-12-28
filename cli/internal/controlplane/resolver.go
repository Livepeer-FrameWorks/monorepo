package controlplane

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/internalpki"
	fwgitops "frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/remoteaccess"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

type Endpoint struct {
	Address       string
	ServerName    string
	AllowInsecure bool
	CACertFile    string
	CACertPEM     string
	cleanup       func()
}

func (e Endpoint) Cleanup() {
	if e.cleanup != nil {
		e.cleanup()
	}
}

type serviceSpec struct {
	configName  string
	manifestID  string
	defaultPort int
	localAddr   func(fwcfg.Endpoints) string
	// replicaAware marks services whose clients accept a comma-separated
	// replica list, so mesh access resolves every host instead of the first.
	replicaAware bool
}

var grpcServices = map[string]serviceSpec{
	"bosun": {configName: "bosun_grpc_addr", manifestID: "bosun", localAddr: func(ep fwcfg.Endpoints) string { return ep.BosunGRPCAddr }},
	"commodore": {
		configName:   "commodore_grpc_addr",
		manifestID:   "commodore",
		localAddr:    func(ep fwcfg.Endpoints) string { return ep.CommodoreGRPCAddr },
		replicaAware: true,
	},
	"quartermaster": {
		configName:   "quartermaster_grpc_addr",
		manifestID:   "quartermaster",
		localAddr:    func(ep fwcfg.Endpoints) string { return ep.QuartermasterGRPCAddr },
		replicaAware: true,
	},
	"purser": {
		configName:   "purser_grpc_addr",
		manifestID:   "purser",
		localAddr:    func(ep fwcfg.Endpoints) string { return ep.PurserGRPCAddr },
		replicaAware: true,
	},
	"periscope": {
		configName:   "periscope_grpc_addr",
		manifestID:   "periscope-query",
		localAddr:    func(ep fwcfg.Endpoints) string { return ep.PeriscopeGRPCAddr },
		replicaAware: true,
	},
	"periscope-query": {
		configName:   "periscope_grpc_addr",
		manifestID:   "periscope-query",
		localAddr:    func(ep fwcfg.Endpoints) string { return ep.PeriscopeGRPCAddr },
		replicaAware: true,
	},
	"signalman": {
		configName: "signalman_grpc_addr",
		manifestID: "signalman",
		localAddr:  func(ep fwcfg.Endpoints) string { return ep.SignalmanGRPCAddr },
	},
	"decklog": {
		configName: "decklog_grpc_addr",
		manifestID: "decklog",
		localAddr:  func(ep fwcfg.Endpoints) string { return ep.DecklogGRPCAddr },
	},
	"navigator": {
		configName: "navigator_grpc_addr",
		manifestID: "navigator",
		localAddr:  func(ep fwcfg.Endpoints) string { return ep.NavigatorGRPCAddr },
	},
	"lookout": {
		configName: "lookout_grpc_addr",
		manifestID: "lookout",
		localAddr:  func(ep fwcfg.Endpoints) string { return ep.LookoutGRPCAddr },
	},
	"skipper": {
		configName: "skipper_grpc_addr",
		manifestID: "skipper",
		localAddr:  func(ep fwcfg.Endpoints) string { return ep.SkipperGRPCAddr },
	},
	"foghorn": {
		configName: "foghorn_grpc_addr",
		manifestID: "foghorn",
		localAddr:  func(ep fwcfg.Endpoints) string { return ep.FoghornGRPCAddr },
	},
}

func init() {
	for key, spec := range grpcServices {
		if spec.defaultPort == 0 {
			if port, ok := servicedefs.DefaultGRPCPort(spec.manifestID); ok {
				spec.defaultPort = port
			}
		}
		grpcServices[key] = spec
	}
}

func ResolveGRPC(ctx context.Context, ctxCfg fwcfg.Context, service string) (Endpoint, error) {
	resolver := NewResolver(ctxCfg)
	ep, err := resolver.ResolveGRPC(ctx, service)
	if err != nil {
		resolver.Close()
		return Endpoint{}, err
	}
	ep.cleanup = resolver.Close
	return ep, nil
}

type Resolver struct {
	ctxCfg           fwcfg.Context
	manifest         *inventory.Manifest
	manifestPath     string
	manifestAgeKey   string
	manifestCleanup  func()
	sshSession       *remoteaccess.Session
	internalCAPEM    string
	internalCALoaded bool
}

func NewResolver(ctxCfg fwcfg.Context) *Resolver {
	return &Resolver{ctxCfg: ctxCfg}
}

// NewResolverWithManifest binds endpoint resolution to an already-resolved invocation manifest. Lifecycle commands
// use this when --manifest/--gitops-dir selected the cluster, so transport resolution cannot silently fall back to a
// different saved context source. The caller retains ownership of the manifest and any source cleanup.
func NewResolverWithManifest(ctxCfg fwcfg.Context, manifest *inventory.Manifest, manifestPath, ageKey string) *Resolver {
	return &Resolver{
		ctxCfg:         ctxCfg,
		manifest:       manifest,
		manifestPath:   manifestPath,
		manifestAgeKey: ageKey,
	}
}

func (r *Resolver) Close() {
	if r == nil {
		return
	}
	if r.sshSession != nil {
		_ = r.sshSession.Close()
		r.sshSession = nil
	}
	if r.manifestCleanup != nil {
		r.manifestCleanup()
		r.manifestCleanup = nil
	}
	r.manifest = nil
	r.manifestPath = ""
	r.manifestAgeKey = ""
	r.internalCAPEM = ""
	r.internalCALoaded = false
}

func (r *Resolver) ResolveGRPC(ctx context.Context, service string) (Endpoint, error) {
	return r.resolveGRPC(ctx, service, "")
}

// ResolveGRPCEntry resolves one named manifest entry of service, for services
// deployed as several per-cell entries (foghorn-eu, foghorn-us). The entry
// applies to ssh and mesh access; a local context has a single endpoint per
// service and resolves as ResolveGRPC does. A saved non-local endpoint
// override is refused because it cannot name a cell.
func (r *Resolver) ResolveGRPCEntry(ctx context.Context, service, entry string) (Endpoint, error) {
	return r.resolveGRPC(ctx, service, strings.TrimSpace(entry))
}

// Manifest returns the manifest ssh and mesh access resolve against, loading
// it on first use. It is nil, without error, for a local-access context.
func (r *Resolver) Manifest(ctx context.Context) (*inventory.Manifest, error) {
	if r == nil {
		return nil, fmt.Errorf("nil control-plane resolver")
	}
	if r.ctxCfg.EffectiveAccessMode() == fwcfg.AccessModeLocal {
		return nil, nil
	}
	return r.loadManifest(ctx)
}

func (r *Resolver) resolveGRPC(ctx context.Context, service, entry string) (Endpoint, error) {
	if r == nil {
		return Endpoint{}, fmt.Errorf("nil control-plane resolver")
	}
	ctxCfg := r.ctxCfg
	spec, ok := grpcServices[service]
	if !ok {
		return Endpoint{}, fmt.Errorf("unknown control-plane gRPC service %q", service)
	}
	manifestID := spec.manifestID
	if entry != "" {
		manifestID = entry
	}
	overrideFor := func(mode string) (string, error) {
		addr := nonLocalOverride(spec.localAddr(ctxCfg.Endpoints))
		if addr != "" && entry != "" && entry != spec.manifestID {
			return "", fmt.Errorf("context %q saves %s=%s, which cannot select manifest entry %q under access_mode=%s; clear the saved endpoint to reach a specific entry", ctxCfg.Name, spec.configName, addr, entry, mode)
		}
		return addr, nil
	}

	switch ctxCfg.EffectiveAccessMode() {
	case fwcfg.AccessModeLocal:
		addr, err := fwcfg.RequireEndpoint(ctxCfg, spec.configName, spec.localAddr(ctxCfg.Endpoints), false)
		if err != nil {
			return Endpoint{}, err
		}
		return savedEndpoint(ctxCfg, addr)
	case fwcfg.AccessModeSSH:
		if ctxCfg.Persona != fwcfg.PersonaPlatform {
			return Endpoint{}, fmt.Errorf("%s requires a platform context when access_mode=ssh; current context %q has persona %q", service, ctxCfg.Name, ctxCfg.Persona)
		}
		addr, err := overrideFor(string(fwcfg.AccessModeSSH))
		if err != nil {
			return Endpoint{}, err
		}
		if addr != "" {
			return savedEndpoint(ctxCfg, addr)
		}
		manifest, err := r.loadManifest(ctx)
		if err != nil {
			return Endpoint{}, err
		}
		if r.sshSession == nil {
			allowInsecure := manifestAllowsInsecureGRPC(ctxCfg, manifest)
			sess, sessErr := remoteaccess.OpenSession(remoteaccess.Options{
				Manifest:      manifest,
				AllowInsecure: allowInsecure,
			})
			if sessErr != nil {
				return Endpoint{}, sessErr
			}
			r.sshSession = sess
		}
		ep, err := r.sshSession.Endpoint(ctx, remoteaccess.ServiceTarget{
			Name:            manifestID,
			DefaultGRPCPort: spec.defaultPort,
			ServerName:      spec.manifestID + ".internal",
		})
		if err != nil {
			return Endpoint{}, err
		}
		caFile, caPEM, err := r.manifestTLSRoots()
		if err != nil {
			return Endpoint{}, err
		}
		return Endpoint{
			Address:       ep.DialAddr,
			ServerName:    ep.ServerName,
			AllowInsecure: ep.Insecure,
			CACertFile:    caFile,
			CACertPEM:     caPEM,
		}, nil
	case fwcfg.AccessModeMesh:
		if ctxCfg.Persona != fwcfg.PersonaPlatform {
			return Endpoint{}, fmt.Errorf("%s requires a platform context when access_mode=mesh; current context %q has persona %q", service, ctxCfg.Name, ctxCfg.Persona)
		}
		overrideAddr, err := overrideFor(string(fwcfg.AccessModeMesh))
		if err != nil {
			return Endpoint{}, err
		}
		if overrideAddr != "" {
			return savedEndpoint(ctxCfg, overrideAddr)
		}
		manifest, err := r.loadManifest(ctx)
		if err != nil {
			return Endpoint{}, err
		}
		addr, err := manifestMeshGRPCAddr(manifest, manifestID, spec.defaultPort, spec.replicaAware)
		if err != nil {
			return Endpoint{}, err
		}
		allowInsecure := manifestAllowsInsecureGRPC(ctxCfg, manifest)
		caFile, caPEM, err := r.manifestTLSRoots()
		if err != nil {
			return Endpoint{}, err
		}
		serverName := ""
		if !allowInsecure {
			serverName = spec.manifestID + ".internal"
		}
		return Endpoint{
			Address:       addr,
			ServerName:    serverName,
			AllowInsecure: allowInsecure,
			CACertFile:    caFile,
			CACertPEM:     caPEM,
		}, nil
	default:
		return Endpoint{}, fmt.Errorf("unsupported access_mode %q in context %q", ctxCfg.AccessMode, ctxCfg.Name)
	}
}

func (r *Resolver) loadManifest(ctx context.Context) (*inventory.Manifest, error) {
	if r.manifest != nil {
		return r.manifest, nil
	}
	manifest, manifestPath, ageKey, cleanup, err := loadContextManifest(ctx, r.ctxCfg)
	if err != nil {
		return nil, err
	}
	r.manifest = manifest
	r.manifestPath = manifestPath
	r.manifestAgeKey = ageKey
	r.manifestCleanup = cleanup
	return manifest, nil
}

// manifestTLSRoots returns the roots internal gRPC TLS verifies against, from
// the first source that is set: the context's tls_ca_cert, the manifest's
// internal_ca_bundle, then the internal CA certificates in the manifest's
// shared env. Only certificates are read from the shared env, so an operator
// JWT context never picks up the service token or the intermediate key.
func (r *Resolver) manifestTLSRoots() (string, string, error) {
	if manifestAllowsInsecureGRPC(r.ctxCfg, r.manifest) {
		return "", "", nil
	}
	if caFile := strings.TrimSpace(r.ctxCfg.Endpoints.TLSCACert); caFile != "" {
		return caFile, "", nil
	}
	if r.internalCALoaded {
		return "", r.internalCAPEM, nil
	}
	manifestDir := ""
	if r.manifestPath != "" {
		manifestDir = filepath.Dir(r.manifestPath)
	}
	if r.manifest != nil && strings.TrimSpace(r.manifest.InternalCABundle) != "" {
		bundle, err := internalpki.ReadPublicCABundle(r.manifest.InternalCABundle, manifestDir)
		if err != nil {
			return "", "", fmt.Errorf("load the manifest's internal_ca_bundle for control-plane TLS: %w", err)
		}
		r.internalCAPEM = bundle
		r.internalCALoaded = true
		return "", r.internalCAPEM, nil
	}
	sharedEnv, err := inventory.LoadSharedEnv(r.manifest, manifestDir, r.manifestAgeKey)
	if err != nil {
		return "", "", fmt.Errorf("load the internal CA for control-plane TLS: no tls_ca_cert in context %q, no internal_ca_bundle in the manifest, and the shared env could not be read: %w", r.ctxCfg.Name, err)
	}
	bundle, err := internalpki.LoadCABundle(sharedEnv, manifestDir)
	if err != nil {
		return "", "", fmt.Errorf("load the internal CA for control-plane TLS: no tls_ca_cert in context %q, no internal_ca_bundle in the manifest, and the shared env holds no usable CA certificates: %w", r.ctxCfg.Name, err)
	}
	r.internalCAPEM = bundle
	r.internalCALoaded = true
	return "", r.internalCAPEM, nil
}

func manifestAllowsInsecureGRPC(ctxCfg fwcfg.Context, manifest *inventory.Manifest) bool {
	if ctxCfg.Endpoints.UseTLS {
		return false
	}
	if ctxCfg.Endpoints.AllowInsecure {
		return true
	}
	if manifest == nil {
		return false
	}
	profile := strings.ToLower(strings.TrimSpace(manifest.Profile))
	return profile == "dev" || profile == "development"
}

func loadContextManifest(ctx context.Context, ctxCfg fwcfg.Context) (*inventory.Manifest, string, string, func(), error) {
	cfg, err := fwcfg.Load()
	if err != nil {
		return nil, "", "", func() {}, err
	}
	rm, err := inventory.ResolveManifestSource(inventory.ResolveInput{
		Env:         fwcfg.MapEnv{},
		Context:     ctxCfg,
		GitHubCfg:   cfg.GitHub,
		GithubFetch: fwgitops.NewGithubAppFetcher(),
		Stdout:      io.Discard,
		Ctx:         ctx,
	})
	if err != nil {
		return nil, "", "", func() {}, fmt.Errorf("resolve manifest for control-plane endpoint: %w", err)
	}
	cleanup := rm.Cleanup
	if cleanup == nil {
		cleanup = func() {}
	}
	manifest, err := inventory.LoadWithHosts(rm.Path, rm.AgeKey)
	if err != nil {
		cleanup()
		return nil, "", "", func() {}, fmt.Errorf("load manifest hosts for control-plane endpoint: %w", err)
	}
	return manifest, rm.Path, rm.AgeKey, cleanup, nil
}

// manifestMeshGRPCAddr returns the mesh gRPC address of serviceName's first
// host, or, with allReplicas, of every host comma-separated in manifest order
// for the clients that balance across replicas (grpcutil.ReplicaTarget).
func manifestMeshGRPCAddr(manifest *inventory.Manifest, serviceName string, defaultPort int, allReplicas bool) (string, error) {
	svc, ok := manifest.Services[serviceName]
	if !ok {
		return "", fmt.Errorf("%s service not found in manifest", serviceName)
	}
	hostKeys := svc.Hosts
	if len(hostKeys) == 0 && svc.Host != "" {
		hostKeys = []string{svc.Host}
	}
	if len(hostKeys) == 0 {
		return "", fmt.Errorf("%s service has no host in manifest", serviceName)
	}
	if !allReplicas {
		hostKeys = hostKeys[:1]
	}
	port := defaultPort
	if svc.GRPCPort != 0 {
		port = svc.GRPCPort
	}
	if port <= 0 {
		return "", fmt.Errorf("%s has no gRPC port", serviceName)
	}
	addrs := make([]string, 0, len(hostKeys))
	for _, hostKey := range hostKeys {
		if _, ok := manifest.GetHost(hostKey); !ok {
			return "", fmt.Errorf("%s host %q not found in manifest", serviceName, hostKey)
		}
		addr := manifest.MeshAddress(hostKey)
		if addr == "" || addr == hostKey {
			return "", fmt.Errorf("%s host %q has no WireGuard mesh address", serviceName, hostKey)
		}
		addrs = append(addrs, net.JoinHostPort(addr, fmt.Sprintf("%d", port)))
	}
	return strings.Join(addrs, ","), nil
}

func nonLocalOverride(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" || fwcfg.IsLocalhostEndpoint(addr) {
		return ""
	}
	return addr
}

func savedEndpoint(ctxCfg fwcfg.Context, addr string) (Endpoint, error) {
	if ctxCfg.Endpoints.UseTLS {
		return Endpoint{Address: addr, CACertFile: strings.TrimSpace(ctxCfg.Endpoints.TLSCACert)}, nil
	}
	if ctxCfg.Endpoints.AllowInsecure || fwcfg.IsLocalhostEndpoint(addr) {
		return Endpoint{Address: addr, AllowInsecure: true}, nil
	}
	return Endpoint{}, fmt.Errorf("saved gRPC endpoint %q requires an explicit transport; run 'frameworks context set-url <service> %s --tls' or use --allow-insecure for plaintext", addr, addr)
}
