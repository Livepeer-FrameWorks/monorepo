package cmd

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/spf13/cobra"
)

type releaseArtifactPin struct {
	Kind     string `json:"kind"`
	Target   string `json:"target,omitempty"`
	Digest   string `json:"digest"`
	Identity string `json:"install_identity,omitempty"`
}

type releaseEvidence struct {
	FormatVersion  int                             `json:"format_version"`
	ObservedFrom   time.Time                       `json:"observed_from"`
	ObservedUntil  time.Time                       `json:"observed_until"`
	Cluster        string                          `json:"cluster,omitempty"`
	ReleaseVersion string                          `json:"release_version"`
	ReleaseCommit  string                          `json:"release_commit"`
	ManifestSHA256 string                          `json:"release_manifest_sha256"`
	CLI            version.Info                    `json:"cli"`
	CLISHA256      string                          `json:"cli_sha256,omitempty"`
	ArtifactPins   map[string][]releaseArtifactPin `json:"release_artifact_pins"`
	Services       []serviceStatus                 `json:"services"`
}

func newReleaseEvidence(cluster string, m *gitops.Manifest, pins map[string][]releaseArtifactPin, services []serviceStatus, from, until time.Time) releaseEvidence {
	return releaseEvidence{
		FormatVersion: 1, ObservedFrom: from, ObservedUntil: until, Cluster: cluster,
		ReleaseVersion: m.PlatformVersion, ReleaseCommit: m.GitCommit, ManifestSHA256: m.ContentSHA256,
		CLI: version.GetInfo(), CLISHA256: cliExecutableSHA256(), ArtifactPins: pins, Services: services,
	}
}

func cliExecutableSHA256() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func manifestArtifactPins(m *gitops.Manifest) map[string][]releaseArtifactPin {
	pins := map[string][]releaseArtifactPin{}
	add := func(name string, p releaseArtifactPin) {
		if p.Digest != "" {
			pins[name] = append(pins[name], p)
		}
	}
	images := func(name, profile, digest string, values map[string]gitops.RegistryImage) {
		add(name, releaseArtifactPin{Kind: "image", Target: profile, Digest: digest})
		for registry, image := range values {
			add(name, releaseArtifactPin{Kind: "image", Target: profile + "/" + registry, Digest: image.Digest})
		}
	}
	archive := func(name, target, url, checksum string) {
		identity := ""
		if url != "" && checksum != "" {
			identity = detect.InstallIdentity(checksum, url)
		}
		add(name, releaseArtifactPin{Kind: "archive", Target: target, Digest: checksum, Identity: identity})
	}
	for _, svc := range m.Services {
		images(svc.Name, "", svc.Digest, svc.Images)
		for profile, v := range svc.Variants {
			images(svc.Name, profile, v.Digest, v.Images)
		}
	}
	for _, iface := range m.Interfaces {
		images(iface.Name, "", iface.Digest, iface.Images)
	}
	for _, bin := range m.NativeBinaries {
		for _, a := range bin.Artifacts {
			archive(bin.Name, a.Arch, a.URL, a.Checksum)
		}
	}
	for _, infra := range m.Infrastructure {
		images(infra.Name, "", infra.Digest, nil)
		for _, a := range infra.Artifacts {
			archive(infra.Name, a.Arch, a.URL, a.Checksum)
		}
	}
	for _, dep := range m.ExternalDependencies {
		images(dep.Name, "", dep.Digest, nil)
		for _, a := range dep.Binaries {
			archive(dep.Name, a.Name, a.URL, a.Checksum)
		}
	}
	for _, entries := range pins {
		slices.SortFunc(entries, func(a, b releaseArtifactPin) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Target, b.Target), cmp.Compare(a.Digest, b.Digest), cmp.Compare(a.Identity, b.Identity))
		})
	}
	return pins
}

func artifactMatch(replica serviceReplicaStatus, pins []releaseArtifactPin) string {
	var kind, observed string
	if replica.Mode == "docker" {
		kind, observed = "image", replica.ArtifactDigest
	} else if replica.NativeArtifact != nil {
		kind, observed = "archive", replica.NativeArtifact.InstallIdentity
	}
	if observed == "" {
		return "unknown"
	}
	hasPin := false
	for _, pin := range pins {
		if pin.Kind != kind {
			continue
		}
		expected := pin.Digest
		if kind == "archive" {
			expected = pin.Identity
		}
		hasPin = hasPin || expected != ""
		if expected == observed {
			return "match"
		}
	}
	if hasPin {
		return "different"
	}
	return "unknown"
}

func changedReleaseArtifacts(before, after map[string][]releaseArtifactPin) []string {
	var changed []string
	for name, pins := range before {
		if !slices.Equal(pins, after[name]) {
			changed = append(changed, name)
		}
	}
	for name := range after {
		if _, present := before[name]; !present {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}

type releaseReplicaComparison struct {
	Service string `json:"service"`
	Host    string `json:"host"`
	Match   string `json:"match"`
}

func compareReleaseReplicas(services []serviceStatus, pins map[string][]releaseArtifactPin) (int, []releaseReplicaComparison) {
	matched := 0
	var findings []releaseReplicaComparison
	for _, svc := range services {
		for _, replica := range svc.Replicas {
			match := "unknown"
			if replica.ArtifactMatch == "match" || replica.ArtifactMatch == "different" {
				match = artifactMatch(replica, pins[firstNonEmpty(svc.ArtifactComponent, svc.Name)])
			}
			if match == "match" {
				matched++
			} else {
				findings = append(findings, releaseReplicaComparison{Service: svc.Name, Host: replica.Host, Match: match})
			}
		}
	}
	return matched, findings
}

func newClusterReleaseCompareCmd() *cobra.Command {
	var selector string
	cmd := &cobra.Command{
		Use:   "compare <evidence.json> [release.yaml]",
		Short: "Compare saved deployment evidence with a release manifest",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			var saved releaseEvidence
			if decodeErr := json.Unmarshal(data, &saved); decodeErr != nil {
				return fmt.Errorf("decode release evidence: %w", decodeErr)
			}
			if saved.FormatVersion != 1 || saved.ManifestSHA256 == "" || saved.ArtifactPins == nil {
				return fmt.Errorf("expected a complete `cluster status --evidence` snapshot")
			}
			m, err := releaseComparisonTarget(cmd, args[1:], selector)
			if err != nil {
				return err
			}
			pins := manifestArtifactPins(m)
			changed := changedReleaseArtifacts(saved.ArtifactPins, pins)
			matched, findings := compareReleaseReplicas(saved.Services, pins)
			identical := saved.ManifestSHA256 == m.ContentSHA256
			if output == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
					RecordedManifest string                     `json:"recorded_manifest_sha256"`
					TargetManifest   string                     `json:"target_manifest_sha256"`
					ManifestMatch    bool                       `json:"manifest_match"`
					Changed          []string                   `json:"changed_components"`
					MatchedReplicas  int                        `json:"matched_replicas"`
					ReplicaFindings  []releaseReplicaComparison `json:"replica_findings,omitempty"`
				}{saved.ManifestSHA256, m.ContentSHA256, identical, changed, matched, findings})
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "Recorded %s %s manifest sha256:%s\n", saved.ReleaseVersion, saved.ReleaseCommit, saved.ManifestSHA256)
			fmt.Fprintf(w, "Target   %s %s manifest sha256:%s\n", m.PlatformVersion, m.GitCommit, m.ContentSHA256)
			fmt.Fprintf(w, "Manifest match: %t\n", identical)
			fmt.Fprintf(w, "Components with changed pins: %s\n", firstNonEmpty(strings.Join(changed, ", "), "none"))
			var differentServices []string
			different := 0
			for _, replica := range findings {
				if replica.Match == "different" {
					different++
					differentServices = append(differentServices, replica.Service)
				}
			}
			fmt.Fprintf(w, "Recorded replicas against target pins: %d match, %d differ, %d unknown\n", matched, different, len(findings)-different)
			if different > 0 {
				fmt.Fprintf(w, "Services with different running artifacts: %s\n", strings.Join(sortedUnique(differentServices), ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&selector, "version", "", "Release to compare with (defaults to cluster channel)")
	return cmd
}

func releaseComparisonTarget(cmd *cobra.Command, files []string, selector string) (*gitops.Manifest, error) {
	if len(files) > 0 {
		if selector != "" {
			return nil, fmt.Errorf("supply a release manifest file or --version")
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			return nil, err
		}
		return gitops.ParseManifest(data)
	}
	rc, err := resolveClusterManifestForOutput(cmd, output == "json")
	if err != nil {
		return nil, err
	}
	defer rc.Cleanup()
	channel, target := gitops.ResolveVersion(firstNonEmpty(selector, rc.Manifest.ResolvedChannel()))
	return gitops.FetchFromRepositoriesContext(cmd.Context(), gitops.FetchOptions{Fresh: true}, rc.ReleaseRepos, channel, target)
}
