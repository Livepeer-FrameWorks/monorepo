package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"frameworks/cli/internal/mesh"
	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	fwv "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/spf13/cobra"
)

// errPassedRollbackCheck stops a harness run at its first step after the release preflight.
var errPassedRollbackCheck = errors.New("harness: passed the rollback check")

// fakeFleet scripts the version each replica reports, keyed "<deploy name>@<host>", and follows deploys.
type fakeFleet struct {
	mu       sync.Mutex
	versions map[string]string
	detected []string
	deploys  []string
	// unhealthy names the version whose readiness check fails.
	unhealthy string
}

type fakeFleetDetector struct {
	fleet *fakeFleet
	host  string
}

func (d fakeFleetDetector) Detect(_ context.Context, service string) (*detect.ServiceState, error) {
	d.fleet.mu.Lock()
	defer d.fleet.mu.Unlock()
	key := service + "@" + d.host
	d.fleet.detected = append(d.fleet.detected, key)
	version, ok := d.fleet.versions[key]
	return &detect.ServiceState{ServiceName: service, Exists: ok, Running: ok, Mode: "native", Version: version}, nil
}

type fakeFleetProvisioner struct {
	fakeTaskProvisioner
	fleet   *fakeFleet
	service string
}

func (p *fakeFleetProvisioner) Deploy(_ context.Context, host inventory.Host, config provisioner.ServiceConfig) error {
	p.fleet.mu.Lock()
	defer p.fleet.mu.Unlock()
	key := p.service + "@" + host.Name
	p.fleet.versions[key] = config.Version
	p.fleet.deploys = append(p.fleet.deploys, key+"="+config.Version)
	return nil
}

func (p *fakeFleetProvisioner) Validate(_ context.Context, _ inventory.Host, config provisioner.ServiceConfig) error {
	if config.Version == p.fleet.unhealthy {
		return errors.New("not ready")
	}
	return nil
}

// installRollbackHarness scripts the fleet and the CLI version, stops a run where it would read cluster runtime data,
// and hides every external program, so no test can reach a host.
func installRollbackHarness(t *testing.T, versions map[string]string) *fakeFleet {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	fleet := &fakeFleet{versions: versions}
	prevDetector, prevProvisioner, prevRuntime, prevVersion := newServiceDetectorFn, taskProvisioner, clusterRuntimeDataFn, fwv.Version
	t.Cleanup(func() {
		newServiceDetectorFn, taskProvisioner, clusterRuntimeDataFn, fwv.Version = prevDetector, prevProvisioner, prevRuntime, prevVersion
	})
	newServiceDetectorFn = func(_ *ssh.Pool, host inventory.Host) serviceDetector {
		return fakeFleetDetector{fleet: fleet, host: host.Name}
	}
	taskProvisioner = func(service string, _ *ssh.Pool) (provisioner.Provisioner, error) {
		return &fakeFleetProvisioner{fleet: fleet, service: service}, nil
	}
	clusterRuntimeDataFn = func(context.Context, *inventory.Manifest, map[string]string, string, string) (map[string]any, error) {
		return nil, errPassedRollbackCheck
	}
	fwv.Version = "v0.3.18"
	return fleet
}

func rollbackManifest() *inventory.Manifest {
	return &inventory.Manifest{
		Type:       "cluster",
		Profile:    "dev",
		RootDomain: "frameworks.test",
		Hosts: map[string]inventory.Host{
			"core-1":  {Name: "core-1", ExternalIP: "192.0.2.1", Cluster: "core"},
			"core-2":  {Name: "core-2", ExternalIP: "192.0.2.2", Cluster: "core"},
			"media-1": {Name: "media-1", ExternalIP: "192.0.2.3", Cluster: "media-eu"},
			"media-2": {Name: "media-2", ExternalIP: "192.0.2.4", Cluster: "media-us"},
		},
		Clusters: map[string]inventory.ClusterConfig{"core": {}, "media-eu": {}, "media-us": {}},
		Services: map[string]inventory.ServiceConfig{
			"commodore":     {Enabled: true, Hosts: []string{"core-1", "core-2"}},
			"quartermaster": {Enabled: true, Hosts: []string{"core-1", "core-2"}},
			"bridge":        {Enabled: true, Host: "core-1"},
			"foghorn-eu":    {Enabled: true, Host: "media-1", Deploy: "foghorn", Cluster: "media-eu"},
			"foghorn-us":    {Enabled: true, Host: "media-2", Deploy: "foghorn", Cluster: "media-us"},
			"chandler-eu":   {Enabled: true, Host: "media-1", Deploy: "chandler", Cluster: "media-eu"},
			"chandler-us":   {Enabled: true, Host: "media-2", Deploy: "chandler", Cluster: "media-us"},
		},
	}
}

func rollbackRelease(version string) *gitops.Manifest {
	release := &gitops.Manifest{PlatformVersion: version}
	for _, service := range []string{"commodore", "quartermaster", "bridge", "foghorn", "chandler", "navigator", "privateer"} {
		release.Services = append(release.Services, gitops.ServiceEntry{
			Name: service, ServiceVersion: version, Image: "example.test/" + service, Digest: "sha256:" + strings.Repeat("a", 64),
		})
	}
	return release
}

// rollbackReleaseRepo writes the release metadata of version to a local GitOps repository.
func rollbackReleaseRepo(t *testing.T, version string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	release := rollbackRelease(version)
	var body strings.Builder
	fmt.Fprintf(&body, "platform_version: %s\nservices:\n", version)
	for _, svc := range release.Services {
		fmt.Fprintf(&body, "  - name: %s\n    service_version: %s\n    image: %s\n    digest: %s\n", svc.Name, svc.ServiceVersion, svc.Image, svc.Digest)
	}
	if err := os.WriteFile(filepath.Join(repo, "releases", version+".yaml"), []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo
}

func rollbackCluster(t *testing.T, manifest *inventory.Manifest, target string) *resolvedCluster {
	t.Helper()
	rc := resolvedClusterWithEnv(manifest, map[string]string{
		"SERVICE_TOKEN":             "service-token",
		"DATABASE_PASSWORD":         "pg-owner",
		"DATABASE_RUNTIME_PASSWORD": "pg-runtime",
		"JWT_SECRET":                "jwt",
		"USAGE_HASH_SECRET":         "usage",
		"FIELD_ENCRYPTION_KEY":      "field",
		"DATABASE_URL":              "postgres://db.invalid/service",

		"CLUSTER_ACCESS_MATERIALIZATION_SECRET": "cluster-access",
	})
	rc.ReleaseRepos = []string{rollbackReleaseRepo(t, target)}
	return rc
}

func rollbackCommand(cmd *cobra.Command) *bytes.Buffer {
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(context.Background())
	return &out
}

func requireRollbackRefusal(t *testing.T, err error, out string, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("the move was not refused\n%s", out)
	}
	for _, text := range append([]string{"[rollback check]"}, want...) {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("error does not mention %q: %v\n%s", text, err, out)
		}
	}
}

// TestUpgradeRefusesRollbackBelowBoundary drives `cluster upgrade <service>` through the real fleet read.
func TestUpgradeRefusesRollbackBelowBoundary(t *testing.T) {
	const eu, us = "foghorn@media-1", "foghorn@media-2"
	tests := []struct {
		name, service, target string
		fleet                 map[string]string
		refused               []string // empty: the move proceeds
	}{
		{"commodore to the previous release", "commodore", "v0.3.16", map[string]string{"commodore@core-1": "v0.3.17-rc1", "commodore@core-2": "v0.3.17-rc1"},
			[]string{"commodore on core-1", "commodore on core-2", "runs v0.3.17-rc1", "v0.3.16", "tenant suspension", "deploy a fixed release or v0.3.17-rc1 or later"}},
		{"quartermaster to the previous release", "quartermaster", "v0.3.16", map[string]string{"quartermaster@core-2": "v0.3.17"},
			[]string{"quartermaster on core-2", "runs v0.3.17", "v0.3.16", "cluster ownership"}},
		{"foghorn to the previous release", "foghorn-eu", "v0.3.16", map[string]string{eu: "v0.3.18"},
			[]string{"foghorn on media-1", "runs v0.3.18", "v0.3.16", "MistServer update"}},
		{"foghorn of another cell counts", "foghorn-eu", "v0.3.16", map[string]string{eu: "v0.3.16", us: "v0.3.17-rc1"},
			[]string{"foghorn on media-2", "runs v0.3.17-rc1"}},
		{"one new replica counts", "commodore", "v0.3.16", map[string]string{"commodore@core-1": "v0.3.16", "commodore@core-2": "v0.3.17-rc3"},
			[]string{"commodore on core-2", "runs v0.3.17-rc3"}},
		{"rc1 to a beta", "commodore", "v0.3.17-beta.1", map[string]string{"commodore@core-1": "v0.3.17-rc1"}, []string{"commodore on core-1", "v0.3.17-beta.1"}},
		{"rc10 is newer than rc1", "commodore", "v0.3.16", map[string]string{"commodore@core-1": "v0.3.17-rc10"}, []string{"runs v0.3.17-rc10"}},
		{"a build past rc1", "commodore", "v0.3.16", map[string]string{"commodore@core-1": "0.3.17-rc1-4-gabcdef1"}, []string{"runs v0.3.17-rc1"}},
		{"unreadable version", "quartermaster", "v0.3.16", map[string]string{"quartermaster@core-1": "dev"}, []string{"quartermaster on core-1", `"dev"`, "v0.3.16"}},

		{"a build before rc1 has no boundary", "commodore", "v0.3.16", map[string]string{"commodore@core-1": "v0.3.17-beta.1"}, nil},
		{"upgrade from the previous release", "commodore", "v0.3.17-rc1", map[string]string{"commodore@core-1": "v0.3.16"}, nil},
		{"upgrade to the final release", "foghorn-us", "v0.3.17", map[string]string{eu: "v0.3.16", us: "v0.3.16"}, nil},
		{"retry after a partial upgrade", "commodore", "v0.3.17-rc1", map[string]string{"commodore@core-1": "v0.3.17-rc1", "commodore@core-2": "v0.3.16"}, nil},
		{"redeploy rc1", "quartermaster", "v0.3.17-rc1", map[string]string{"quartermaster@core-1": "v0.3.17-rc1"}, nil},
		{"rc1 to rc3", "commodore", "v0.3.17-rc3", map[string]string{"commodore@core-1": "v0.3.17-rc1"}, nil},
		{"rc1 to rc10", "commodore", "v0.3.17-rc10", map[string]string{"commodore@core-1": "v0.3.17-rc1"}, nil},
		{"rc1 to the final release", "commodore", "v0.3.17", map[string]string{"commodore@core-1": "v0.3.17-rc1"}, nil},
		{"final release carrying rc1 artifacts", "commodore", "v0.3.17", map[string]string{"commodore@core-1": "v0.3.17-rc1", "commodore@core-2": "v0.3.17"}, nil},
		{"a safe earlier build", "commodore", "v0.3.17-rc1", map[string]string{"commodore@core-1": "v0.3.17"}, nil},
		{"another service is not affected", "bridge", "v0.3.16", map[string]string{"bridge@core-1": "v0.3.17-rc1", "commodore@core-1": "v0.3.17-rc1"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installRollbackHarness(t, tt.fleet)
			cmd := newClusterUpgradeCmd()
			out := rollbackCommand(cmd)
			_, err := runUpgrade(cmd, rollbackCluster(t, rollbackManifest(), tt.target), tt.service, tt.target, true, false, true, false, true, true, false)
			if len(tt.refused) == 0 {
				if !errors.Is(err, errPassedRollbackCheck) {
					t.Fatalf("err = %v, want the move to proceed\n%s", err, out)
				}
				return
			}
			requireRollbackRefusal(t, err, out.String(), tt.refused...)
		})
	}
}

// A target at or above every boundary reads no replica.
func TestUpgradeToSafeTargetReadsNoVersions(t *testing.T) {
	fleet := installRollbackHarness(t, map[string]string{"commodore@core-1": "v0.3.17-rc1"})
	cmd := newClusterUpgradeCmd()
	rollbackCommand(cmd)
	if _, err := runUpgrade(cmd, rollbackCluster(t, rollbackManifest(), "v0.3.17-rc1"), "commodore", "v0.3.17-rc1", true, false, true, false, true, true, false); !errors.Is(err, errPassedRollbackCheck) {
		t.Fatalf("err = %v", err)
	}
	if len(fleet.detected) != 0 {
		t.Fatalf("detected %v, want no reads", fleet.detected)
	}
}

// `upgrade --all` refuses before it starts the first service, even when only a later service blocks the move.
func TestUpgradeAllRefusesRollbackBeforeFirstService(t *testing.T) {
	installRollbackHarness(t, map[string]string{"quartermaster@core-1": "v0.3.16", "foghorn@media-2": "v0.3.17-rc1"})
	cmd := newClusterUpgradeCmd()
	out := rollbackCommand(cmd)
	err := runUpgradeAll(cmd, rollbackCluster(t, rollbackManifest(), "v0.3.16"), "v0.3.16", true, false, true, false, true, true)
	requireRollbackRefusal(t, err, out.String(), "foghorn on media-2", "runs v0.3.17-rc1", "v0.3.16")
	if strings.Contains(out.String(), "] Upgrading ") {
		t.Fatalf("a service upgrade started before the refusal:\n%s", out)
	}
}

func TestReleaseApplyRollbackBoundary(t *testing.T) {
	for _, tt := range []struct {
		target, running string
		refused         bool
	}{
		{"v0.3.16", "v0.3.17-rc1", true},
		{"v0.3.17-beta.1", "v0.3.17", true},
		{"v0.3.17-rc1", "v0.3.16", false},
		{"v0.3.17", "v0.3.17-rc1", false},
	} {
		for _, service := range []string{"commodore@core-1", "foghorn@media-2", "quartermaster@core-2"} {
			t.Run(service+"_"+tt.running+"_to_"+tt.target, func(t *testing.T) {
				h := &releaseApplyHarness{}
				h.install(t)
				installRollbackHarness(t, map[string]string{service: tt.running})
				fetchReleaseManifestFn = func(gitops.FetchOptions, []string, string, string) (*gitops.Manifest, error) {
					return rollbackRelease(tt.target), nil
				}
				prevAccounts := releasePrepareAccountsFn
				t.Cleanup(func() { releasePrepareAccountsFn = prevAccounts })
				releasePrepareAccountsFn = func(*cobra.Command, *resolvedCluster, *ssh.Pool, string, string) (func(context.Context, bool) error, error) {
					return nil, errPassedRollbackCheck
				}
				cmd := newClusterReleaseApplyCmd()
				out := rollbackCommand(cmd)
				err := runReleaseApply(cmd, rollbackCluster(t, rollbackManifest(), tt.target), releaseApplyOptions{version: tt.target, yes: true})
				if h.mutationCalled {
					t.Error("release apply changed the cluster")
				}
				if tt.refused {
					name, host, _ := strings.Cut(service, "@")
					requireRollbackRefusal(t, err, out.String(), name+" on "+host, "runs "+tt.running, tt.target)
				} else if !errors.Is(err, errPassedRollbackCheck) {
					t.Fatalf("err = %v, want the move to proceed\n%s", err, out)
				}
			})
		}
	}
}

// `cluster provision` deploys the cluster release, or a service's own manifest version when that is set.
func TestProvisionRefusesRollbackBelowBoundary(t *testing.T) {
	for _, tt := range []struct {
		name, target, pinned string
		refused              bool
	}{
		{"older release", "v0.3.16", "", true},
		{"older service version in the manifest", "v0.3.17-rc1", "v0.3.16", true},
		{"channel as service version", "v0.3.17-rc1", "stable", false},
		{"same release", "v0.3.17-rc1", "", false},
	} {
		for service, host := range map[string]string{"commodore": "core-1", "quartermaster": "core-1", "foghorn": "core-1"} {
			t.Run(tt.name+"/"+service, func(t *testing.T) {
				installRollbackHarness(t, map[string]string{service + "@" + host: "v0.3.17-rc1"})
				privateKey, publicKey, err := mesh.GenerateKeyPair()
				if err != nil {
					t.Fatal(err)
				}
				manifest := rollbackManifest()
				manifest.Hosts = map[string]inventory.Host{"core-1": {
					Name: "core-1", ExternalIP: "192.0.2.1", Cluster: "core",
					WireguardIP: "10.88.0.1", WireguardPublicKey: publicKey, WireguardPrivateKey: privateKey, WireguardPort: 51820,
				}}
				manifest.WireGuard = &inventory.WireGuardConfig{Enabled: true, MeshCIDR: "10.88.0.0/16"}
				manifest.Clusters = map[string]inventory.ClusterConfig{"core": {}}
				manifest.Services = map[string]inventory.ServiceConfig{
					service:     {Enabled: true, Host: host, Version: tt.pinned, Cluster: "core"},
					"navigator": {Enabled: true, Host: host},
					"privateer": {Enabled: true, Host: host},
				}
				if service == "foghorn" {
					manifest.Services["chandler"] = inventory.ServiceConfig{Enabled: true, Host: host, Cluster: "core"}
				}
				cmd := newClusterProvisionCmd()
				out := rollbackCommand(cmd)
				err = runProvision(cmd, rollbackCluster(t, manifest, tt.target), "all", tt.target, true, false, false, false)
				if tt.refused {
					requireRollbackRefusal(t, err, out.String(), service+" on "+host, "runs v0.3.17-rc1", "v0.3.16")
				} else if err == nil || !strings.Contains(err.Error(), "missing required operator config") && !strings.Contains(err.Error(), "service env contract fails") {
					t.Fatalf("err = %v, want provision to reach its service env check\n%s", err, out)
				}
			})
		}
	}
}

// TestAutomaticRollbackCrossesBoundary pins that a replica whose new build fails its readiness check returns to
// v0.3.16 while another replica of the service already runs v0.3.17-rc1, and that retrying the upgrade then works.
func TestAutomaticRollbackCrossesBoundary(t *testing.T) {
	for _, service := range []string{"commodore", "quartermaster", "foghorn"} {
		if slices.Contains(releases.RollbackDisabledFor("v0.3.17-rc1"), service) {
			t.Errorf("v0.3.17 turns off automatic rollback of %s", service)
		}
	}
	for _, service := range []string{"commodore", "quartermaster"} {
		t.Run(service, func(t *testing.T) {
			const target = "v0.3.17-rc1"
			fleet := installRollbackHarness(t, map[string]string{service + "@core-1": target, service + "@core-2": "v0.3.16"})
			fleet.unhealthy = target
			clusterRuntimeDataFn = func(context.Context, *inventory.Manifest, map[string]string, string, string) (map[string]any, error) {
				return map[string]any{"service_token": "service-token", "system_tenant_id": "system-tenant"}, nil
			}
			manifest := rollbackManifest()
			manifest.Services = map[string]inventory.ServiceConfig{service: manifest.Services[service]}
			upgrade := func() error {
				cmd := newClusterUpgradeCmd()
				rollbackCommand(cmd)
				_, err := runUpgrade(cmd, rollbackCluster(t, manifest, target), service, target, false, false, true, false, true, true, false)
				return err
			}
			synctest.Test(t, func(t *testing.T) {
				if err := upgrade(); err == nil || !strings.Contains(err.Error(), "rolled back to v0.3.16") {
					t.Fatalf("err = %v, want an automatic rollback to v0.3.16", err)
				}
			})
			want := []string{service + "@core-2=" + target, service + "@core-2=v0.3.16"}
			if !slices.Equal(fleet.deploys, want) {
				t.Fatalf("deploys = %v, want %v", fleet.deploys, want)
			}
			fleet.unhealthy = ""
			synctest.Test(t, func(t *testing.T) {
				if err := upgrade(); err != nil {
					t.Fatalf("retry: %v", err)
				}
			})
			if got := fleet.versions[service+"@core-2"]; got != target {
				t.Fatalf("after the retry core-2 runs %s", got)
			}
		})
	}

	// A whole Foghorn upgrade also reads each cell's authority from the database, so this case starts at the
	// per-replica upgrade that performs the rollback.
	t.Run("foghorn", func(t *testing.T) {
		const target = "v0.3.17-rc1"
		fleet := installRollbackHarness(t, map[string]string{"foghorn@media-1": "v0.3.16", "foghorn@media-2": target})
		fleet.unhealthy = target
		manifest := rollbackManifest()
		foghorn := manifest.Services["foghorn-eu"]
		foghorn.Config = map[string]string{
			"DATABASE_URL":                       "postgres://db.invalid/foghorn_eu",
			"FOGHORN_BALANCER_CAPABILITY_SECRET": "capability",
			"FOGHORN_STATE_ENCRYPTION_KEY":       "state",
		}
		manifest.Services["foghorn-eu"] = foghorn
		rc := rollbackCluster(t, manifest, target)
		info, err := rollbackRelease(target).GetServiceInfo("foghorn")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Test(t, func(t *testing.T) {
			cmd := newClusterUpgradeCmd()
			out := rollbackCommand(cmd)
			_, err := upgradeServiceOnHost(t.Context(), cmd, rc, nil, manifest, manifest.Hosts["media-1"], "foghorn-eu", "foghorn", info,
				map[string]any{"service_token": "service-token", "system_tenant_id": "system-tenant"}, false, false, false, false)
			if err == nil || !strings.Contains(err.Error(), "rolled back to v0.3.16") {
				t.Fatalf("err = %v, want an automatic rollback to v0.3.16\n%s", err, out)
			}
		})
		if want := []string{"foghorn@media-1=" + target, "foghorn@media-1=v0.3.16"}; !slices.Equal(fleet.deploys, want) {
			t.Fatalf("deploys = %v, want %v", fleet.deploys, want)
		}
	})
}
