package gitops

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestFreshFetchDetectsAnUpdatedManifestUnderTheSameTag(t *testing.T) {
	var updated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		commit := "before"
		if updated.Load() {
			commit = "after"
		}
		if _, err := w.Write([]byte("platform_version: v0.3.18\ngit_commit: " + commit + "\n")); err != nil {
			t.Errorf("write release manifest: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	opts := FetchOptions{Repository: server.URL, CacheDir: t.TempDir(), RetryCount: 1}
	fetcher, err := NewFetcher(opts)
	if err != nil {
		t.Fatal(err)
	}
	old, err := fetcher.FetchContext(t.Context(), "stable", "v0.3.18")
	if err != nil {
		t.Fatal(err)
	}
	updated.Store(true)
	opts.Fresh = true
	fresh, err := NewFetcher(opts)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := fresh.FetchContext(t.Context(), "stable", "v0.3.18")
	if err != nil || latest.GitCommit != "after" || latest.ContentSHA256 == old.ContentSHA256 {
		t.Fatalf("fresh manifest after update = %+v, error %v", latest, err)
	}
	server.Close()
	if _, err := fresh.FetchContext(t.Context(), "stable", "v0.3.18"); err == nil {
		t.Fatal("an evidence fetch must not fall back to an older cached manifest")
	}
}

func TestResolveVersionNormalization(t *testing.T) {
	tests := []struct {
		input   string
		channel string
		version string
	}{
		{input: "", channel: "stable", version: "latest"},
		{input: "latest", channel: "candidate", version: "latest"},
		{input: "stable", channel: "stable", version: "latest"},
		{input: "candidate", channel: "candidate", version: "latest"},
		{input: "rc", channel: "rc", version: "latest"},
		{input: "v1.2.3", channel: "stable", version: "v1.2.3"},
		{input: "1.2.3", channel: "stable", version: "v1.2.3"},
		// A concrete RC tag resolves to the rc channel (not stable) so it is fetched/published on the rc channel.
		{input: "1.2.3-rc1", channel: "rc", version: "v1.2.3-rc1"},
		{input: "v0.2.97-rc1", channel: "rc", version: "v0.2.97-rc1"},
		{input: "v1.2.3+build7", channel: "stable", version: "v1.2.3+build7"},
	}

	for _, tc := range tests {
		channel, version := ResolveVersion(tc.input)
		if channel != tc.channel || version != tc.version {
			t.Fatalf("ResolveVersion(%q) = %s/%s, expected %s/%s", tc.input, channel, version, tc.channel, tc.version)
		}
	}
}

func TestResolveManifestToRepoPath(t *testing.T) {
	tests := []struct {
		name        string
		manifestDir string
		relPath     string
		want        string
		wantErr     bool
	}{
		{
			name:        "env_files entry with parent traversal",
			manifestDir: "clusters/production",
			relPath:     "../../secrets/production.env",
			want:        "secrets/production.env",
		},
		{
			name:        "hosts_file in same directory",
			manifestDir: "clusters/production",
			relPath:     "hosts.enc.yaml",
			want:        "clusters/production/hosts.enc.yaml",
		},
		{
			name:        "absolute path rejected in repo mode",
			manifestDir: "clusters/production",
			relPath:     "/etc/frameworks/env",
			wantErr:     true,
		},
		{
			name:        "path escaping repo root is rejected",
			manifestDir: "clusters/production",
			relPath:     "../../../escape",
			wantErr:     true,
		},
		{
			name:        "root-level manifest same-dir ref",
			manifestDir: ".",
			relPath:     "secrets.env",
			want:        "secrets.env",
		},
		{
			name:        "root-level manifest parent escape rejected",
			manifestDir: ".",
			relPath:     "../outside",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveManifestToRepoPath(tt.manifestDir, tt.relPath)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for relPath=%q, got %q", tt.relPath, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("resolveManifestToRepoPath(%q, %q) = %q, want %q", tt.manifestDir, tt.relPath, got, tt.want)
			}
		})
	}
}

func TestFetchPinnedVersion(t *testing.T) {
	t.Parallel()

	manifestYAML := []byte("platform_version: v1.2.3\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/releases/v1.2.3.yaml" {
			t.Errorf("unexpected path: %s (expected /releases/v1.2.3.yaml)", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(manifestYAML)
	}))
	t.Cleanup(server.Close)

	fetcher, err := NewFetcher(FetchOptions{
		Repository: server.URL,
		CacheDir:   t.TempDir(),
		RetryCount: 1,
	})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}

	manifest, err := fetcher.Fetch("stable", "v1.2.3")
	if err != nil {
		t.Fatalf("expected fetch to succeed: %v", err)
	}
	if manifest.PlatformVersion != "v1.2.3" {
		t.Fatalf("unexpected version: %s", manifest.PlatformVersion)
	}
}

func TestFetchLatestResolvesChannelPointer(t *testing.T) {
	t.Parallel()

	channelYAML := []byte("platform_version: v2.0.0\nmanifest: releases/v2.0.0.yaml\nupdated_at: 2026-01-01T00:00:00Z\n")
	manifestYAML := []byte("platform_version: v2.0.0\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/channels/rc.yaml":
			_, _ = w.Write(channelYAML)
		case "/releases/v2.0.0.yaml":
			_, _ = w.Write(manifestYAML)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	fetcher, err := NewFetcher(FetchOptions{
		Repository: server.URL,
		CacheDir:   t.TempDir(),
		RetryCount: 1,
	})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}

	manifest, err := fetcher.Fetch("rc", "latest")
	if err != nil {
		t.Fatalf("expected fetch to succeed: %v", err)
	}
	if manifest.PlatformVersion != "v2.0.0" {
		t.Fatalf("unexpected version: %s", manifest.PlatformVersion)
	}
}

func TestFetchRetriesTransientFailure(t *testing.T) {
	t.Parallel()

	attempts := 0
	manifestYAML := []byte("platform_version: v1.2.3\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 3 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(manifestYAML)
	}))
	t.Cleanup(server.Close)

	fetcher, err := NewFetcher(FetchOptions{
		Repository:     server.URL,
		CacheDir:       t.TempDir(),
		RetryCount:     3,
		RetryDelay:     1 * time.Millisecond,
		PinnedTTL:      1 * time.Hour,
		PinnedMaxStale: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}

	manifest, err := fetcher.Fetch("stable", "v1.2.3")
	if err != nil {
		t.Fatalf("expected fetch to succeed: %v", err)
	}
	if manifest.PlatformVersion != "v1.2.3" {
		t.Fatalf("unexpected manifest version: %s", manifest.PlatformVersion)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
}

func TestFetchStaleCacheFallbackOnFetchFailure(t *testing.T) {
	t.Parallel()

	// The cache entry must carry the SAME release identity it is keyed under (v1.2.3); an identity-mismatched or
	// sentinel platform_version is now rejected as an unusable cache entry.
	manifestYAML := []byte("platform_version: v1.2.3\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n")
	cacheDir := t.TempDir()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	fetcher, err := NewFetcher(FetchOptions{
		Repository:     server.URL,
		CacheDir:       cacheDir,
		PinnedTTL:      1 * time.Second,
		PinnedMaxStale: 1 * time.Hour,
		RetryCount:     1,
		RetryDelay:     1 * time.Millisecond,
		LatestTTL:      1 * time.Second,
		LatestMaxStale: 1 * time.Hour,
	})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}

	cachePath, metaPath := fetcher.cachePaths("stable", "v1.2.3")
	if mkdirErr := os.MkdirAll(filepath.Dir(cachePath), 0755); mkdirErr != nil {
		t.Fatalf("failed to create cache dir: %v", mkdirErr)
	}
	if writeErr := os.WriteFile(cachePath, manifestYAML, 0644); writeErr != nil {
		t.Fatalf("failed to write cache: %v", writeErr)
	}
	if metaErr := fetcher.writeMetadata(metaPath, time.Now().Add(-2*time.Second)); metaErr != nil {
		t.Fatalf("failed to write metadata: %v", metaErr)
	}

	manifest, err := fetcher.Fetch("stable", "v1.2.3")
	if err != nil {
		t.Fatalf("expected cached fallback, got error: %v", err)
	}
	if manifest.PlatformVersion != "v1.2.3" {
		t.Fatalf("expected cached manifest v1.2.3, got %s", manifest.PlatformVersion)
	}
}

func TestFetchLocalResolvesChannelPointer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "channels"), 0755)
	os.MkdirAll(filepath.Join(dir, "releases"), 0755)
	os.WriteFile(filepath.Join(dir, "channels", "stable.yaml"), []byte("platform_version: v3.0.0\nmanifest: releases/v3.0.0.yaml\n"), 0644)
	os.WriteFile(filepath.Join(dir, "releases", "v3.0.0.yaml"), []byte("platform_version: v3.0.0\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n"), 0644)

	fetcher, err := NewFetcher(FetchOptions{
		Repository: dir,
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}

	manifest, err := fetcher.Fetch("stable", "latest")
	if err != nil {
		t.Fatalf("expected fetch to succeed: %v", err)
	}
	if manifest.PlatformVersion != "v3.0.0" {
		t.Fatalf("expected v3.0.0, got %s", manifest.PlatformVersion)
	}
}

func TestFetchFromRepositoriesFallsBackToSecondRepository(t *testing.T) {
	t.Parallel()

	first := httptest.NewServer(http.NotFoundHandler())
	defer first.Close()
	secondRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(secondRepo, "channels"), 0755); err != nil {
		t.Fatalf("mkdir channels: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(secondRepo, "releases"), 0755); err != nil {
		t.Fatalf("mkdir releases: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secondRepo, "channels", "rc.yaml"), []byte("platform_version: v9.9.9\nmanifest: releases/v9.9.9.yaml\n"), 0644); err != nil {
		t.Fatalf("write rc channel: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secondRepo, "releases", "v9.9.9.yaml"), []byte("platform_version: v9.9.9\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n"), 0644); err != nil {
		t.Fatalf("write release manifest: %v", err)
	}

	manifest, err := FetchFromRepositories(FetchOptions{
		CacheDir:   t.TempDir(),
		RetryCount: 1,
	}, []string{first.URL, secondRepo}, "rc", "latest")
	if err != nil {
		t.Fatalf("expected fallback fetch to succeed: %v", err)
	}
	if manifest.PlatformVersion != "v9.9.9" {
		t.Fatalf("expected fallback manifest version v9.9.9, got %s", manifest.PlatformVersion)
	}
}

func TestCachePathsAreRepositoryScoped(t *testing.T) {
	t.Parallel()

	f1, err := NewFetcher(FetchOptions{Repository: "/tmp/repo-a", CacheDir: t.TempDir()})
	if err != nil {
		t.Fatalf("fetcher 1: %v", err)
	}
	f2, err := NewFetcher(FetchOptions{Repository: "/tmp/repo-b", CacheDir: f1.cacheDir})
	if err != nil {
		t.Fatalf("fetcher 2: %v", err)
	}

	cache1, _ := f1.cachePaths("stable", "latest")
	cache2, _ := f2.cachePaths("stable", "latest")
	if cache1 == cache2 {
		t.Fatalf("expected repository-scoped cache paths, got identical path %s", cache1)
	}
}

func TestGetServiceInfoBinaryOnlyService(t *testing.T) {
	m := &Manifest{
		PlatformVersion: "v1.2.3",
		NativeBinaries: []NativeBinary{
			{
				Name: "privateer",
				Artifacts: []Artifact{
					{Arch: "linux-amd64", File: "privateer-linux-amd64.tar.gz", URL: "https://example.com/privateer-linux-amd64.tar.gz"},
					{Arch: "linux-arm64", File: "privateer-linux-arm64.tar.gz"},
				},
			},
		},
	}

	info, err := m.GetServiceInfo("privateer")
	if err != nil {
		t.Fatalf("expected to find privateer: %v", err)
	}
	if info.Name != "privateer" {
		t.Fatalf("expected name privateer, got %s", info.Name)
	}
	if info.Version != "v1.2.3" {
		t.Fatalf("expected platform version v1.2.3, got %s", info.Version)
	}

	bin, err := info.GetBinary("linux", "amd64")
	if err != nil {
		t.Fatalf("expected amd64 binary: %v", err)
	}
	if bin.URL != "https://example.com/privateer-linux-amd64.tar.gz" {
		t.Fatalf("expected full URL, got %s", bin.URL)
	}

	// File is preserved alongside URL
	bin, err = info.GetBinary("linux", "arm64")
	if err != nil {
		t.Fatalf("expected arm64 binary: %v", err)
	}
	if bin.File != "privateer-linux-arm64.tar.gz" {
		t.Fatalf("expected filename preserved, got %s", bin.File)
	}

	// Not found
	_, err = m.GetServiceInfo("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent service")
	}
}

func TestGetServiceInfoBinaryOnlyCarryForwardPreservesVersion(t *testing.T) {
	m := &Manifest{
		PlatformVersion: "v1.3.0",
		NativeBinaries: []NativeBinary{{
			Name:        "privateer",
			CarriedFrom: "v1.2.3",
			Artifacts:   []Artifact{{Arch: "linux-amd64", URL: "https://example.com/v1.2.3/privateer.tar.gz"}},
		}},
	}

	info, err := m.GetServiceInfo("privateer")
	if err != nil {
		t.Fatalf("GetServiceInfo: %v", err)
	}
	if info.Version != "v1.2.3" {
		t.Fatalf("expected carried version v1.2.3, got %s", info.Version)
	}
}

func TestBinaryOnlyReleaseProvenance(t *testing.T) {
	const root = "https://github.com/Livepeer-FrameWorks/monorepo/releases/download/"
	for _, name := range []string{"privateer", "helmsman"} {
		t.Run(name, func(t *testing.T) {
			m := &Manifest{
				PlatformVersion: "v0.3.20-rc3",
				NativeBinaries: []NativeBinary{{
					Name: name, CarriedFrom: "v0.3.20-rc2",
					Artifacts: []Artifact{
						{Arch: "linux-amd64", URL: root + "v0.3.20-rc1/frameworks-" + name + "-v0.3.20-rc1-linux-amd64.tar.gz"},
						{Arch: "darwin-arm64", URL: root + "v0.3.20-rc1/frameworks-" + name + "-v0.3.20-rc1-darwin-arm64.zip"},
					},
				}},
			}
			info, err := m.GetServiceInfo(name)
			if err != nil {
				t.Fatal(err)
			}
			if info.Version != "v0.3.20-rc1" || info.CarriedFrom != "v0.3.20-rc2" || info.ReleaseVersion != "v0.3.20-rc3" {
				t.Errorf("build=%s baseline=%s release=%s, want rc1/rc2/rc3", info.Version, info.CarriedFrom, info.ReleaseVersion)
			}
			m.NativeBinaries[0].Artifacts[1].URL = root + "v0.3.20-rc2/frameworks-" + name + "-v0.3.20-rc2-darwin-arm64.zip"
			if err := m.ValidateServiceArtifacts(); err == nil {
				t.Error("accepted mixed binary build versions across architectures")
			}
		})
	}
}

func TestGetServiceInfoPrefersURLOverFile(t *testing.T) {
	m := &Manifest{
		Services: []ServiceEntry{
			{Name: "bridge", ServiceVersion: "0.1.0", Image: "img", Digest: "sha256:abc"},
		},
		NativeBinaries: []NativeBinary{
			{
				Name: "bridge",
				Artifacts: []Artifact{
					{Arch: "linux-amd64", File: "bridge.tar.gz", URL: "https://example.com/bridge.tar.gz"},
				},
			},
		},
	}

	info, err := m.GetServiceInfo("bridge")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bin, err := info.GetBinary("linux", "amd64")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if bin.URL != "https://example.com/bridge.tar.gz" {
		t.Fatalf("expected URL, got %s", bin.URL)
	}
}

func TestGetServiceInfoReturnsServiceVersionVerbatim(t *testing.T) {
	// service_version is the artefact provenance label; trust it as
	// written. Carry-forward entries preserve the baseline tag and we
	// must not silently rewrite that to the umbrella platform_version
	// (Foghorn would push a no-op update across every edge node).
	m := &Manifest{
		PlatformVersion: "v0.2.40",
		Services: []ServiceEntry{
			{Name: "bridge", ServiceVersion: "v0.2.37", Image: "img", Digest: "sha256:abc"},
		},
	}

	info, err := m.GetServiceInfo("bridge")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Version != "v0.2.37" {
		t.Fatalf("version=%q, want carried baseline tag v0.2.37", info.Version)
	}
}

func TestGetServiceInfoFallsBackToPlatformVersionWhenServiceVersionEmpty(t *testing.T) {
	// Defensive fallback for a malformed manifest where service_version
	// is missing entirely. From v0.2.40 the release workflow always
	// stamps it, so this branch should be unreachable in practice — kept
	// to avoid a downstream "" propagating into ComponentVersion display.
	m := &Manifest{
		PlatformVersion: "v0.2.40",
		Services: []ServiceEntry{
			{Name: "bridge", ServiceVersion: "", Image: "img", Digest: "sha256:abc"},
		},
	}

	info, err := m.GetServiceInfo("bridge")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Version != "v0.2.40" {
		t.Fatalf("version=%q, want platform_version fallback v0.2.40", info.Version)
	}
}

// An interface (chartroom/foredeck/logbook) is pinned by image DIGEST. GetServiceInfo must NOT return an empty
// version — that makes image resolution fall back to latest/stable and records a blank deployed version. It stamps the
// service_version when present, else the platform version, and always exposes the exact image@digest via FullImage.
func TestGetServiceInfoInterfaceVersionNeverEmpty(t *testing.T) {
	m := &Manifest{
		PlatformVersion: "v0.2.97",
		Interfaces: []InterfaceEntry{
			{Name: "chartroom", Image: "ghcr.io/x/chartroom", Digest: "sha256:abc"},
			{Name: "foredeck", ServiceVersion: "v0.2.97", Image: "ghcr.io/x/foredeck", Digest: "sha256:def"},
		},
	}

	cr, err := m.GetServiceInfo("chartroom")
	if err != nil {
		t.Fatalf("chartroom: %v", err)
	}
	if cr.Version != "v0.2.97" {
		t.Fatalf("chartroom version=%q, want platform_version fallback v0.2.97 (not empty)", cr.Version)
	}
	if cr.FullImage != "ghcr.io/x/chartroom@sha256:abc" {
		t.Fatalf("chartroom FullImage=%q, want the pinned image@digest", cr.FullImage)
	}

	fd, err := m.GetServiceInfo("foredeck")
	if err != nil {
		t.Fatalf("foredeck: %v", err)
	}
	if fd.Version != "v0.2.97" {
		t.Fatalf("foredeck version=%q, want its stamped service_version", fd.Version)
	}
}

func TestValidateServiceArtifactsAllowsCarryForwardVersionSkew(t *testing.T) {
	m := &Manifest{
		PlatformVersion: "v0.2.59",
		Services: []ServiceEntry{
			{Name: "bridge", ServiceVersion: "v0.2.57"},
			{Name: "commodore", ServiceVersion: "v0.2.59"},
			{Name: "foghorn", ServiceVersion: "v0.2.57"},
			{Name: "quartermaster", ServiceVersion: "v0.2.59"},
		},
	}
	if err := m.ValidateServiceArtifacts(); err != nil {
		t.Fatalf("ValidateServiceArtifacts rejected carry-forward version skew: %v", err)
	}
}

func TestValidateServiceArtifactsRejectsNativeBinaryVersionDrift(t *testing.T) {
	m := &Manifest{
		PlatformVersion: "v0.2.60",
		Services: []ServiceEntry{
			{Name: "bridge", ServiceVersion: "v0.2.60"},
			{Name: "commodore", ServiceVersion: "v0.2.60"},
			{Name: "foghorn", ServiceVersion: "v0.2.60"},
			{Name: "quartermaster", ServiceVersion: "v0.2.60"},
		},
		NativeBinaries: []NativeBinary{
			{
				Name: "bridge",
				Artifacts: []Artifact{
					{Arch: "linux-amd64", URL: "https://example.test/releases/v0.2.57/frameworks-bridge-v0.2.57-linux-amd64.tar.gz"},
				},
			},
		},
	}
	if err := m.ValidateServiceArtifacts(); err == nil {
		t.Fatal("ValidateServiceArtifacts accepted native binary URL outside service version")
	}
}

func TestFetcherAcceptsCarryForwardVersionSkew(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "channels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "channels", "stable.yaml"), []byte("platform_version: v0.2.59\nmanifest: releases/v0.2.59.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `platform_version: v0.2.59
services:
  - name: bridge
    service_version: v0.2.57
  - name: commodore
    service_version: v0.2.59
  - name: foghorn
    service_version: v0.2.57
  - name: quartermaster
    service_version: v0.2.59
`
	if err := os.WriteFile(filepath.Join(repo, "releases", "v0.2.59.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	fetcher, err := NewFetcher(FetchOptions{Repository: repo, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetcher.Fetch("stable", "latest"); err != nil {
		t.Fatalf("Fetch rejected carry-forward version skew: %v", err)
	}
}

func TestFetchUsesNormalizedVersionCacheKey(t *testing.T) {
	t.Parallel()

	fetcher, err := NewFetcher(FetchOptions{
		CacheDir:       t.TempDir(),
		Offline:        true,
		PinnedTTL:      1 * time.Hour,
		PinnedMaxStale: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}

	manifest := &Manifest{PlatformVersion: "v1.2.3"}
	if saveErr := fetcher.saveToCache("stable", "v1.2.3", manifest); saveErr != nil {
		t.Fatalf("failed to save cache: %v", saveErr)
	}

	got, err := fetcher.Fetch("stable", "1.2.3")
	if err != nil {
		t.Fatalf("expected cache hit, got error: %v", err)
	}
	if got.PlatformVersion != "v1.2.3" {
		t.Fatalf("expected cached manifest, got %s", got.PlatformVersion)
	}
}

func TestFetchLocalReadsAnEditedReleaseWithinTheCacheTTL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "releases"), 0755)
	release := filepath.Join(dir, "releases", "v0.3.10.yaml")
	pin := func(engine string) {
		body := "platform_version: v0.3.10\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure:\n" +
			"  - name: yugabyte\n    version: \"" + engine + "\"\n"
		if err := os.WriteFile(release, []byte(body), 0644); err != nil {
			t.Fatalf("write release: %v", err)
		}
	}
	pin("2026.1.1.2")

	fetcher, err := NewFetcher(FetchOptions{Repository: dir, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}
	if _, fetchErr := fetcher.Fetch("stable", "v0.3.10"); fetchErr != nil {
		t.Fatalf("first fetch: %v", fetchErr)
	}

	// A pinned release is cached for a day; the repository on disk still decides what this release pins.
	pin("2025.2.3.0")
	manifest, err := fetcher.Fetch("stable", "v0.3.10")
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	infra := manifest.GetInfrastructure("yugabyte")
	if infra == nil {
		t.Fatal("fetched manifest has no yugabyte entry")
	}
	if infra.Version != "2025.2.3.0" {
		t.Fatalf("yugabyte version = %q, want the edited 2025.2.3.0", infra.Version)
	}
}

func TestFetchLocalRequiresExplicitOfflineWhenTheRepositoryIsUnreadable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cache := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "releases"), 0755)
	release := filepath.Join(dir, "releases", "v1.0.0.yaml")
	os.WriteFile(release, []byte("platform_version: v1.0.0\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n"), 0644)

	fetcher, err := NewFetcher(FetchOptions{Repository: dir, CacheDir: cache})
	if err != nil {
		t.Fatalf("failed to create fetcher: %v", err)
	}
	if _, fetchErr := fetcher.Fetch("stable", "v1.0.0"); fetchErr != nil {
		t.Fatalf("first fetch: %v", fetchErr)
	}
	if removeErr := os.Remove(release); removeErr != nil {
		t.Fatalf("remove release: %v", removeErr)
	}
	if manifest, fetchErr := fetcher.Fetch("stable", "v1.0.0"); fetchErr == nil || manifest != nil {
		t.Fatalf("live local fetch hid missing release: manifest=%v err=%v", manifest, fetchErr)
	}
	fetcher.offline = true
	manifest, err := fetcher.Fetch("stable", "v1.0.0")
	if err != nil {
		t.Fatalf("expected the cached copy to serve the fetch: %v", err)
	}
	if manifest.PlatformVersion != "v1.0.0" {
		t.Fatalf("platform version = %q, want v1.0.0", manifest.PlatformVersion)
	}
}
