package gitops

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Manifest represents a release manifest from the gitops repo (actual CI/CD format)
type Manifest struct {
	ContentSHA256   string    `yaml:"-" json:"-"`
	PlatformVersion string    `yaml:"platform_version"`
	GitCommit       string    `yaml:"git_commit"`
	ReleaseDate     time.Time `yaml:"release_date"`
	// MinCLIVersion is the lowest `frameworks` CLI SemVer that may deploy this release. Carried in the FETCHED
	// metadata (not just the CLI's embedded catalog) so an OUTDATED CLI learns it is too old and fails closed BEFORE
	// running migrations/upgrades, instead of silently proceeding with stale knowledge.
	MinCLIVersion string `yaml:"min_cli_version,omitempty"`
	// RequiredTransitions lists the reconciliation-transition handler ids this release requires the CLI to run. Also
	// carried in the fetched metadata so a CLI whose compiled registry is missing one fails the release closed rather
	// than silently skipping a required convergence step it never knew about.
	RequiredTransitions []string `yaml:"required_transitions,omitempty"`
	// RollbackDisabled lists deploy names for which THIS release's `cluster upgrade` must NOT attempt automatic
	// rollback: their readiness contract changed such that a restored previous binary cannot pass the current health
	// gate (rollback would report a successful restoration as a failed check; recover by redeploy/forward-fix). This is
	// per-RELEASE metadata read from the fetched manifest, not a permanent code exception — a release that lists no
	// deploy name here keeps ordinary rollback for every service.
	RollbackDisabled []string `yaml:"rollback_disabled,omitempty"`
	// MinSourceVersion is the effective source floor of this release (see releases.MinSourceVersionFor). The CLI
	// requires it to equal the floor its embedded catalog derives, so a release and the CLI deploying it cannot
	// disagree about which running releases may move to it.
	MinSourceVersion     string                `yaml:"min_source_version,omitempty"`
	Services             []ServiceEntry        `yaml:"services"`
	NativeBinaries       []NativeBinary        `yaml:"native_binaries"`
	Interfaces           []InterfaceEntry      `yaml:"interfaces"`
	Infrastructure       []InfrastructureEntry `yaml:"infrastructure"`
	ExternalDependencies []ExternalDependency  `yaml:"external_dependencies,omitempty"`
}

// ExternalDependency represents an external dependency (e.g. MistServer)
type ExternalDependency struct {
	Name         string                `yaml:"name"`
	Image        string                `yaml:"image,omitempty"`
	Digest       string                `yaml:"digest,omitempty"`
	ReleaseURL   string                `yaml:"release_url,omitempty"`
	ReleaseTag   string                `yaml:"release_tag,omitempty"`
	Binaries     []ExternalBinary      `yaml:"binaries,omitempty"`
	ReleaseIndex *ExternalReleaseIndex `yaml:"release_index,omitempty"`
	Raw          map[string]any        `yaml:",inline"` // Preserve dependency fields this CLI does not consume.
}

// ExternalBinary represents a binary artifact for an external dependency.
// Checksum format is "<algo>:<hex>" with algo in {sha256, sha512}.
type ExternalBinary struct {
	Name      string `yaml:"name"`
	URL       string `yaml:"url,omitempty"`
	Checksum  string `yaml:"checksum,omitempty"`
	SizeBytes int64  `yaml:"size_bytes,omitempty"`
}

// ExternalReleaseIndex is the immutable variant contract published by an
// external dependency and embedded into a platform release.
type ExternalReleaseIndex struct {
	Schema         string                     `yaml:"schema"`
	ReleaseTag     string                     `yaml:"release_tag"`
	RuntimeTag     string                     `yaml:"runtime_tag"`
	SourceRevision string                     `yaml:"source_revision"`
	DefaultProfile string                     `yaml:"default_profile"`
	Profiles       map[string]ExternalProfile `yaml:"profiles"`
}

// ExternalProfile describes one runtime implementation and its supported
// target platforms.
type ExternalProfile struct {
	Family              string   `yaml:"family"`
	Version             string   `yaml:"version,omitempty"`
	CUDAVersion         string   `yaml:"cuda_version,omitempty"`
	Installation        string   `yaml:"installation,omitempty"`
	CPUFallback         bool     `yaml:"cpu_fallback,omitempty"`
	ProbeCommands       []string `yaml:"probe_commands,omitempty"`
	DevicePaths         []string `yaml:"device_paths,omitempty"`
	OptionalDevicePaths []string `yaml:"optional_device_paths,omitempty"`
	DriverLibraries     []string `yaml:"driver_libraries,omitempty"`
	// SystemPackages lists the profile's own host packages; the release index
	// already merges them into each platform's Host.SystemPackages, which is
	// what provisioning installs.
	SystemPackages []string                    `yaml:"system_packages,omitempty"`
	Platforms      map[string]ExternalPlatform `yaml:"platforms"`
}

// ExternalPlatform carries the exact image and native artifact for one
// profile/platform pair.
type ExternalPlatform struct {
	Host                  ExternalHost    `yaml:"host"`
	ReferenceRuntimeImage string          `yaml:"reference_runtime_image,omitempty"`
	Image                 *RegistryImage  `yaml:"image,omitempty"`
	Artifact              *ExternalBinary `yaml:"artifact,omitempty"`
}

// ExternalHost is the installation contract needed by native deployment.
type ExternalHost struct {
	OS             string   `yaml:"os,omitempty"`
	Distribution   string   `yaml:"distribution,omitempty"`
	Release        string   `yaml:"release,omitempty"`
	MinimumRelease string   `yaml:"minimum_release,omitempty"`
	LibC           string   `yaml:"libc,omitempty"`
	Architecture   string   `yaml:"architecture,omitempty"`
	PackageManager string   `yaml:"package_manager,omitempty"`
	SystemPackages []string `yaml:"system_packages,omitempty"`
	LoaderPaths    []string `yaml:"loader_paths,omitempty"`
}

// ServiceEntry represents a single service in the manifest
type ServiceEntry struct {
	Name           string                    `yaml:"name"`
	ServiceVersion string                    `yaml:"service_version"`
	Image          string                    `yaml:"image"`
	Digest         string                    `yaml:"digest"`
	Images         map[string]RegistryImage  `yaml:"images,omitempty"`
	Variants       map[string]ServiceVariant `yaml:"variants,omitempty"`
	SourceHash     string                    `yaml:"source_hash,omitempty"`
	CarriedFrom    string                    `yaml:"carried_from,omitempty"`
}

// ServiceVariant is a profile-specific image for a first-party service.
type ServiceVariant struct {
	Image  string                   `yaml:"image"`
	Digest string                   `yaml:"digest"`
	Images map[string]RegistryImage `yaml:"images,omitempty"`
}

// RegistryImage is an alternate registry location for the same release image.
type RegistryImage struct {
	Image  string `yaml:"image"`
	Digest string `yaml:"digest"`
}

// NativeBinary represents native binaries for a service
type NativeBinary struct {
	Name        string     `yaml:"name"`
	SourceHash  string     `yaml:"source_hash,omitempty"`
	CarriedFrom string     `yaml:"carried_from,omitempty"`
	Artifacts   []Artifact `yaml:"artifacts"`
}

// Artifact represents a single binary artifact.
// Checksum format is "<algo>:<hex>" with algo in {sha256, sha512}.
type Artifact struct {
	Arch      string `yaml:"arch"` // linux-amd64, linux-arm64, etc.
	File      string `yaml:"file"` // filename
	URL       string `yaml:"url,omitempty"`
	Checksum  string `yaml:"checksum,omitempty"`
	SizeBytes int64  `yaml:"size_bytes,omitempty"`
}

// InterfaceEntry represents an interface service (chartroom, foredeck)
type InterfaceEntry struct {
	Name           string                   `yaml:"name"`
	ServiceVersion string                   `yaml:"service_version,omitempty"`
	Image          string                   `yaml:"image"`
	Digest         string                   `yaml:"digest"`
	StaticBundle   string                   `yaml:"static_bundle,omitempty"`
	Images         map[string]RegistryImage `yaml:"images,omitempty"`
	SourceHash     string                   `yaml:"source_hash,omitempty"`
	CarriedFrom    string                   `yaml:"carried_from,omitempty"`
}

// InfrastructureEntry represents an infrastructure component pinned by a
// platform release. Artifacts is populated for components that raw-download
// a tarball/binary instead of pulling from an OS package manager or Docker
// registry. Digest is the OCI manifest digest for content-addressed Docker
// pulls; when present, the resolver returns image@digest.
type InfrastructureEntry struct {
	Name      string     `yaml:"name"`
	Version   string     `yaml:"version"`
	Image     string     `yaml:"image,omitempty"`
	Digest    string     `yaml:"digest,omitempty"`
	Artifacts []Artifact `yaml:"artifacts,omitempty"`
}

// GetInfrastructure looks up an infrastructure entry by name.
func (m *Manifest) GetInfrastructure(name string) *InfrastructureEntry {
	for i := range m.Infrastructure {
		if m.Infrastructure[i].Name == name {
			return &m.Infrastructure[i]
		}
	}
	return nil
}

// IsRollbackDisabled reports whether THIS release's metadata disables automatic rollback for a deploy name (see
// Manifest.RollbackDisabled). cluster upgrade consults it so a one-release readiness-contract cut is enforced from
// release data, not a permanent per-service code exception.
func (m *Manifest) IsRollbackDisabled(deployName string) bool {
	return slices.Contains(m.RollbackDisabled, deployName)
}

// GetArtifact returns the artifact for the given arch (linux-amd64, linux-arm64, ...),
// or nil if the infra entry has no artifact for that arch.
func (e *InfrastructureEntry) GetArtifact(arch string) *Artifact {
	for i := range e.Artifacts {
		if e.Artifacts[i].Arch == arch {
			return &e.Artifacts[i]
		}
	}
	return nil
}

// ServiceInfo holds release information for a service (helper struct).
// Binaries is keyed by arch and preserves URL + Checksum from the manifest so
// callers can do integrity-verified downloads.
type ServiceInfo struct {
	Name      string
	Version   string
	Image     string
	Digest    string
	Images    map[string]RegistryImage
	Variants  map[string]ServiceVariant
	Binaries  map[string]Artifact
	FullImage string
	// ReleaseVersion is the platform release whose manifest listed this
	// artifact; CarriedFrom is set when that release carried the artifact
	// forward from an earlier release instead of rebuilding it.
	ReleaseVersion string
	CarriedFrom    string
}

// ValidateServiceArtifacts verifies each service's native artifacts match that
// service's own release identity. Carry-forward may intentionally leave
// different services at different versions; dependency-aware release hashing
// decides when a service must rebuild.
func (m *Manifest) ValidateServiceArtifacts() error {
	if m == nil {
		return nil
	}
	if !supportsServiceArtifactValidation(m.PlatformVersion) {
		return nil
	}
	for _, svc := range m.Services {
		version := strings.TrimSpace(svc.ServiceVersion)
		if version == "" {
			version = strings.TrimSpace(m.PlatformVersion)
		}
		if err := m.validateNativeBinaryVersion(svc.Name, version); err != nil {
			return err
		}
	}
	for _, nb := range m.NativeBinaries {
		if slices.ContainsFunc(m.Services, func(svc ServiceEntry) bool { return svc.Name == nb.Name }) {
			continue
		}
		if _, err := nb.buildVersion(m.PlatformVersion); err != nil {
			return err
		}
	}
	return nil
}

func supportsServiceArtifactValidation(version string) bool {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.Split(version, ".")
	if len(parts) < 3 {
		return true
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	patch, patchErr := strconv.Atoi(parts[2])
	if majorErr != nil || minorErr != nil || patchErr != nil {
		return true
	}
	if major != 0 {
		return major > 0
	}
	if minor != 2 {
		return minor > 2
	}
	return patch >= 40
}

// ValidateServiceCohorts is kept for callers compiled against the old method
// name. It no longer enforces cross-service version equality.
func (m *Manifest) ValidateServiceCohorts() error {
	return m.ValidateServiceArtifacts()
}

func (m *Manifest) validateNativeBinaryVersion(name, version string) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return nil
	}
	for _, nb := range m.NativeBinaries {
		if nb.Name != name {
			continue
		}
		for _, artifact := range nb.Artifacts {
			if artifact.URL == "" || strings.Contains(artifact.URL, version) {
				continue
			}
			return fmt.Errorf("release manifest %s has %s native artifact %s outside service version %s", m.PlatformVersion, name, artifact.URL, version)
		}
	}
	return nil
}

// GetExternalDependency looks up an external dependency by name (e.g., "mistserver", "caddy").
func (m *Manifest) GetExternalDependency(name string) *ExternalDependency {
	for i := range m.ExternalDependencies {
		if m.ExternalDependencies[i].Name == name {
			return &m.ExternalDependencies[i]
		}
	}
	return nil
}

// GetBinary returns the full binary record for the given os-arch key, or nil
// if the dependency carries no artifact for that arch.
func (d *ExternalDependency) GetBinary(arch string) *ExternalBinary {
	for i := range d.Binaries {
		if d.Binaries[i].Name == arch {
			return &d.Binaries[i]
		}
	}
	return nil
}

// RuntimeBinaryForPlatform returns the runtime (non-debug) binary tarball
// whose asset name carries the given "<os>-<arch>" token. External
// dependency binaries keep their full release asset filenames (e.g.
// mistserver-linux-amd64-<tag>.tar.gz), so exact-name lookups like
// GetBinary("linux-amd64") do not match them; this is the canonical way to
// resolve a platform's runtime artifact. Only ".tar.gz" assets qualify
// (mirroring the CI selector), so checksum/SBOM/signature sidecar assets
// that embed the platform token are never mistaken for the binary.
func (d *ExternalDependency) RuntimeBinaryForPlatform(platform string) *ExternalBinary {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		return nil
	}
	for i := range d.Binaries {
		bin := &d.Binaries[i]
		name := strings.ToLower(strings.TrimSpace(bin.Name))
		if bin.URL == "" || IsDebugAssetName(name) || strings.Contains(name, "-onnx-") {
			continue
		}
		if name == platform {
			return bin
		}
		if strings.HasSuffix(name, ".tar.gz") && strings.Contains(name, "-"+platform+"-") {
			return bin
		}
	}
	return nil
}

// DebugBinaryForPlatform returns the debug-symbol asset of the platform's
// default runtime binary, or nil when the release has none.
func (d *ExternalDependency) DebugBinaryForPlatform(platform string) *ExternalBinary {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		return nil
	}
	for i := range d.Binaries {
		bin := &d.Binaries[i]
		if bin.URL != "" && IsDebugAssetName(bin.Name) && strings.Contains(strings.ToLower(bin.Name), platform) {
			return bin
		}
	}
	return nil
}

// RuntimeVariantForPlatform returns the exact indexed profile/platform pair.
func (d *ExternalDependency) RuntimeVariantForPlatform(profile, platform string) *ExternalPlatform {
	if d.ReleaseIndex == nil {
		return nil
	}
	profile = strings.ToLower(strings.TrimSpace(profile))
	platform = strings.ToLower(strings.TrimSpace(platform))
	entry, ok := d.ReleaseIndex.Profiles[profile]
	if !ok {
		return nil
	}
	variant, ok := entry.Platforms[platform]
	if !ok {
		return nil
	}
	return &variant
}

// IsDebugAssetName reports whether a release asset name is a debug-symbol
// artifact rather than a runtime binary.
func IsDebugAssetName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.Contains(lower, "-debug-") ||
		strings.HasSuffix(lower, "-debug.tar.gz") ||
		strings.HasSuffix(lower, ".debug") ||
		strings.Contains(lower, "/debug/")
}

// FetchOptions configures manifest fetching
type FetchOptions struct {
	Channel        string        // stable | candidate | rc (legacy)
	Version        string        // v1.2.3 | latest
	CacheDir       string        // Local cache directory
	Offline        bool          // Use cache only, don't fetch
	Fresh          bool          // Require the current source bytes, without consulting the cache
	Repository     string        // GitOps repository URL (or local path)
	LatestTTL      time.Duration // Cache TTL for latest (channel) manifests
	LatestMaxStale time.Duration // Maximum staleness for latest manifests
	PinnedTTL      time.Duration // Cache TTL for pinned versions
	PinnedMaxStale time.Duration // Maximum staleness for pinned versions
	RetryCount     int           // Retry attempts for remote fetch
	RetryDelay     time.Duration // Base retry delay for remote fetch
}
