package provisioner

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/gitops"
)

// moleculeArtifactSource is one released artifact a role's Molecule scenario
// reads from the environment, under <prefix>_URL and <prefix>_CHECKSUM, or for
// a MistServer host <prefix>_PACKAGES and <prefix>_PACKAGE_MANAGER.
type moleculeArtifactSource struct {
	prefix string
	kind   string // "service", "mistserver", "mistserver_host" or "caddy"
	name   string // service name or MistServer profile
}

// moleculeArtifactSources lists, per role, the released artifacts its default
// scenario reads from the environment. They resolve as edge provisioning
// resolves them.
var moleculeArtifactSources = map[string][]moleculeArtifactSource{
	"helmsman":  {{"HELMSMAN_ARTIFACT", "service", "helmsman"}},
	"privateer": {{"PRIVATEER_ARTIFACT", "service", "privateer"}},
	"mistserver": {
		{"MISTSERVER_ARTIFACT", "mistserver", "cpu"},
		{"MISTSERVER_RUNTIME", "mistserver_host", "cpu"},
	},
	"edge": {
		{"EDGE_MISTSERVER_ARTIFACT", "mistserver", "cpu"},
		{"EDGE_MISTSERVER_RUNTIME", "mistserver_host", "cpu"},
		{"EDGE_HELMSMAN_ARTIFACT", "service", "helmsman"},
		{"EDGE_CADDY_ARTIFACT", "caddy", ""},
	},
}

// MoleculeArtifactVariables returns the environment variables
// MoleculeArtifactEnv sets for a role.
func MoleculeArtifactVariables(role string) []string {
	var names []string
	for _, source := range moleculeArtifactSources[role] {
		if source.kind == "mistserver_host" {
			names = append(names, source.prefix+"_PACKAGES", source.prefix+"_PACKAGE_MANAGER")
		} else {
			names = append(names, source.prefix+"_URL", source.prefix+"_CHECKSUM")
		}
	}
	return names
}

// MoleculeArtifactEnv returns the role's artifact variables, in
// MoleculeArtifactVariables order, from a release manifest for a Linux host of
// the given architecture. A role without artifacts returns none.
func MoleculeArtifactEnv(manifest *gitops.Manifest, role, arch string) ([][2]string, error) {
	var env [][2]string
	platform := "linux-" + arch
	for _, source := range moleculeArtifactSources[role] {
		var url, checksum string
		var err error
		switch source.kind {
		case "service":
			url, checksum, err = edgeServiceBinary(manifest, source.name, "linux", arch)
		case "caddy":
			url, checksum, err = edgeCaddyBinary(manifest, platform, "linux", arch)
		case "mistserver", "mistserver_host":
			var host gitops.ExternalHost
			url, checksum, host, err = edgeExternalVariantBinary(manifest, "mistserver", platform, source.name)
			if err == nil && source.kind == "mistserver_host" {
				packages, marshalErr := json.Marshal(append([]string{}, host.SystemPackages...))
				if marshalErr != nil {
					return nil, marshalErr
				}
				env = append(env, [2]string{source.prefix + "_PACKAGES", string(packages)},
					[2]string{source.prefix + "_PACKAGE_MANAGER", strings.TrimSpace(host.PackageManager)})
				continue
			}
		default:
			err = fmt.Errorf("unknown artifact kind %q", source.kind)
		}
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", role, source.prefix, err)
		}
		if url == "" || checksum == "" {
			return nil, fmt.Errorf("%s %s: release %s has no URL or checksum", role, source.prefix, manifest.PlatformVersion)
		}
		env = append(env, [2]string{source.prefix + "_URL", url}, [2]string{source.prefix + "_CHECKSUM", checksum})
	}
	return env, nil
}

// MoleculeHasArtifacts reports whether the role's scenario reads released artifacts.
func MoleculeHasArtifacts(role string) bool {
	return len(moleculeArtifactSources[role]) > 0
}

// SelectMoleculeRelease returns the newest published release whose version the
// release catalog declares. It tries the candidate channel (every release tag,
// release candidates included), then the stable channel, then each catalog
// version newest first as a pinned release. fetch takes a channel and a
// version, "latest" for the channel's pointer, as gitops.Fetcher does.
func SelectMoleculeRelease(fetch func(channel, version string) (*gitops.Manifest, error), catalog []releases.Release) (*gitops.Manifest, error) {
	known := map[string]bool{}
	versions := make([]string, 0, len(catalog))
	for _, release := range catalog {
		known[releases.BaseVersion(release.Version)] = true
		versions = append(versions, release.Version)
	}
	var errs []error
	for _, channel := range []string{"candidate", "stable"} {
		manifest, err := fetch(channel, "latest")
		if err != nil {
			errs = append(errs, fmt.Errorf("%s channel: %w", channel, err))
			continue
		}
		if known[releases.BaseVersion(manifest.PlatformVersion)] {
			return manifest, nil
		}
		errs = append(errs, fmt.Errorf("%s channel points at %s, which the release catalog does not declare", channel, manifest.PlatformVersion))
	}
	slices.SortFunc(versions, func(a, b string) int { return releases.CompareSemver(b, a) })
	for _, version := range versions {
		channel, _ := gitops.ResolveVersion(version)
		manifest, err := fetch(channel, version)
		if err == nil {
			return manifest, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", version, err))
	}
	return nil, fmt.Errorf("no published release of a catalog version: %w", errors.Join(errs...))
}
