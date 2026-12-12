package cmd

import (
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
)

func TestReleaseEvidenceDetectsRetagAndPreservesCarriedArtifacts(t *testing.T) {
	yaml := `platform_version: v0.3.18
services:
  - name: bridge
    digest: sha256:bridge-before
interfaces:
  - name: chartroom
    digest: sha256:chartroom-rc8
`
	old, err := gitops.ParseManifest([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := gitops.ParseManifest([]byte(strings.Replace(yaml, "bridge-before", "bridge-after", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if old.PlatformVersion != fresh.PlatformVersion || old.ContentSHA256 == "" || old.ContentSHA256 == fresh.ContentSHA256 {
		t.Fatalf("same tag must preserve the difference in release manifest content")
	}
	if got := changedReleaseArtifacts(manifestArtifactPins(old), manifestArtifactPins(fresh)); !slices.Equal(got, []string{"bridge"}) {
		t.Fatalf("changed artifacts = %v", got)
	}
}

func TestReleaseEvidenceDistinguishesRunningNativeHashFromVerifiedArchive(t *testing.T) {
	observation := &detect.NativeArtifactObservation{ExecutableSHA256: "running-binary"}
	replica := serviceReplicaStatus{Mode: "native", Deployed: "v0.3.18", NativeArtifact: observation}
	pins := []releaseArtifactPin{{Kind: "archive", Digest: "archive-sha", Identity: "current-pin"}}
	if got := artifactMatch(replica, pins); got != "unknown" {
		t.Fatalf("a running binary without a verified receipt is %q, want unknown", got)
	}
	observation.InstallIdentity = "old-pin"
	if got := artifactMatch(replica, pins); got != "different" {
		t.Fatalf("the previously installed archive is %q, want different", got)
	}
	observation.InstallIdentity = "current-pin"
	if got := artifactMatch(replica, pins); got != "match" {
		t.Fatalf("the verified archive is %q, want match", got)
	}
}

func TestReleaseEvidenceCompareChecksObservedReplicasEvenWhenTheirManifestMatches(t *testing.T) {
	pins := map[string][]releaseArtifactPin{"foghorn": {{Kind: "image", Digest: "sha256:new"}}}
	services := []serviceStatus{{Name: "foghorn-eu", ArtifactComponent: "foghorn", Replicas: []serviceReplicaStatus{
		{Host: "eu-1", Mode: "docker", ArtifactDigest: "sha256:old", ArtifactMatch: "different"},
		{Host: "eu-2", Mode: "docker", ArtifactDigest: "sha256:new", ArtifactMatch: "match"},
		{Host: "eu-3", Mode: "docker", ArtifactDigest: "sha256:new", ArtifactMatch: "unknown"},
	}}}
	matched, findings := compareReleaseReplicas(services, pins)
	want := []releaseReplicaComparison{{Service: "foghorn-eu", Host: "eu-1", Match: "different"}, {Service: "foghorn-eu", Host: "eu-3", Match: "unknown"}}
	if matched != 1 || !slices.Equal(findings, want) {
		t.Fatalf("matched %d and findings %+v, want one match and %+v", matched, findings, want)
	}
}

func TestKafkaDoctorRespectsTheBrokerAuthStage(t *testing.T) {
	if got := kafkaDoctorBrokerPort(19092, kafkaAuthEnforced); got != 19094 {
		t.Fatalf("enforced listener port = %d, want the SASL port 19094", got)
	}
	if got := kafkaDoctorBrokerPort(19092, kafkaAuthListen); got != 19092 {
		t.Fatalf("staged listener port = %d, want the available plaintext port 19092", got)
	}
}

func TestDoctorCanCheckCrashesInTheRolloutWindow(t *testing.T) {
	cmd := newClusterDoctorCmd()
	if cmd.Flags().Lookup("crashes-since") == nil {
		t.Fatal("doctor needs a crash lookback that starts at the release or test window")
	}
}
