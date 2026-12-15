package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const goLivepeerResolver = "scripts/resolve-golivepeer-release.sh"

// A release bakes the go-livepeer release the release workflow picks when the tag is pushed. The
// dev stack must run that same release, so both resolve it through one script and the stack carries
// no go-livepeer version of its own that could fall behind.
func TestStackRunsTheGoLivepeerReleaseTheReleaseWorkflowResolves(t *testing.T) {
	workflow, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workflow), goLivepeerResolver) {
		t.Fatalf("release workflow must resolve go-livepeer through %s", goLivepeerResolver)
	}
	if strings.Contains(string(workflow), "go-livepeer/releases/latest") {
		t.Fatalf("release workflow queries the latest go-livepeer release itself instead of through %s", goLivepeerResolver)
	}

	up, err := os.ReadFile("../../scripts/stack/up.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(up), goLivepeerResolver) {
		t.Fatalf("scripts/stack/up.sh must run the go-livepeer release %s resolves", goLivepeerResolver)
	}

	compose, err := os.ReadFile("../../docker-compose.stack.yml")
	if err != nil {
		t.Fatal(err)
	}
	if pin := regexp.MustCompile(`go-livepeer:v[0-9]+\.[0-9]+\.[0-9]+`).Find(compose); pin != nil {
		t.Fatalf("docker-compose.stack.yml hardcodes %s, which drifts from the release the platform bakes", pin)
	}
}

// The release resolves go-livepeer in a job of its own that waits for nothing, so a missing go-livepeer release or
// image fails the run in its first minutes instead of after every image and binary is built. The manifest only reads
// the result.
func TestReleaseResolvesGoLivepeerBeforeTheBuilds(t *testing.T) {
	jobs := readReleaseWorkflow(t).Jobs
	resolve, ok := jobs["resolve-golivepeer"]
	if !ok {
		t.Fatal("release workflow has no resolve-golivepeer job")
	}
	if resolve.Needs != nil {
		t.Errorf("resolve-golivepeer waits for %v", resolve.Needs)
	}
	resolves := false
	for _, step := range resolve.Steps {
		resolves = resolves || strings.Contains(step.Run, goLivepeerResolver)
	}
	if !resolves {
		t.Errorf("resolve-golivepeer must resolve go-livepeer through %s", goLivepeerResolver)
	}
	manifest := jobs["manifest"]
	needs, _ := manifest.Needs.([]any)
	found := false
	for _, need := range needs {
		found = found || need == "resolve-golivepeer"
	}
	if !found {
		t.Error("manifest does not need resolve-golivepeer")
	}
	for _, step := range manifest.Steps {
		if strings.Contains(step.Run, goLivepeerResolver) {
			t.Errorf("manifest step %q resolves go-livepeer again", step.Name)
		}
	}
}
