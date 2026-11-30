package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

type fakeMediaIndexSource struct {
	manifest *inventory.Manifest
	failing  string
	response *foghornpb.DiagnoseMediaIndexesResponse
	calls    []string
	rebuilds int
}

func (f *fakeMediaIndexSource) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}

func (f *fakeMediaIndexSource) DiagnoseMediaIndexes(_ context.Context, entry string, rebuild bool, limit int32) (*foghornpb.DiagnoseMediaIndexesResponse, error) {
	f.calls = append(f.calls, entry)
	if rebuild {
		f.rebuilds++
	}
	if limit != 7 {
		return nil, errors.New("limit was not passed on")
	}
	if entry == f.failing {
		return nil, errors.New("cell unreachable")
	}
	return f.response, nil
}

func sampleMediaIndexDiagnosis() *foghornpb.DiagnoseMediaIndexesResponse {
	return &foghornpb.DiagnoseMediaIndexesResponse{
		Requirements: []*foghornpb.MediaIndexRequirement{{Format: "mkv", Version: 9}},
		Counts:       []*foghornpb.MediaIndexCount{{Format: "mkv", Current: 4, Outdated: 1, Unknown: 1}},
		Outdated: []*foghornpb.OutdatedMediaIndex{
			{ArtifactHash: "old", ArtifactType: "vod", Format: "mkv", Version: new(int64(2)), RequiredVersion: 9, JobStatus: "failed", LastError: "no progress"},
			{ArtifactHash: "never-reported", ArtifactType: "clip", Format: "mkv", RequiredVersion: 9},
		},
		Queued: 2,
	}
}

func TestMediaIndexDiagnoseReadsEveryCell(t *testing.T) {
	src := &fakeMediaIndexSource{manifest: perCellFoghornManifest(), failing: "foghorn-eu", response: sampleMediaIndexDiagnosis()}
	var out bytes.Buffer
	err := runMediaIndexDiagnose(t.Context(), &out, src, "operator-jwt", "", false, 7, false)
	if err == nil || !strings.Contains(err.Error(), "1 of 2") {
		t.Fatalf("error = %v, want one of two cells failed", err)
	}
	if !slices.Equal(src.calls, []string{"foghorn-eu", "foghorn-us"}) || src.rebuilds != 0 {
		t.Fatalf("calls = %v with %d rebuilds, want both enabled cells and none", src.calls, src.rebuilds)
	}
	for _, want := range []string{"cell unreachable", "version 9 required; 4 current, 1 outdated, 1 unknown", "vod old", "version=2 required=9", `last_rebuild=failed error="no progress"`, "clip never-reported", "version=unknown"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "started") {
		t.Errorf("a read claims to have started rebuilds:\n%s", out.String())
	}
}

func TestMediaIndexDiagnoseRebuildsOneCellAsJSON(t *testing.T) {
	src := &fakeMediaIndexSource{manifest: perCellFoghornManifest(), response: sampleMediaIndexDiagnosis()}
	var out bytes.Buffer
	if err := runMediaIndexDiagnose(t.Context(), &out, src, "operator-jwt", "foghorn-us", true, 7, true); err != nil {
		t.Fatal(err)
	}
	var cells []struct {
		FoghornService string `json:"foghorn_service"`
		Diagnosis      struct {
			Queued int `json:"queued"`
		} `json:"diagnosis"`
	}
	if err := json.Unmarshal(out.Bytes(), &cells); err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 || cells[0].FoghornService != "foghorn-us" || cells[0].Diagnosis.Queued != 2 || src.rebuilds != 1 {
		t.Fatalf("cells = %+v with %d rebuilds", cells, src.rebuilds)
	}
}

// Without versions from any edge nothing was checked, which must not read as "all current".
func TestMediaIndexDiagnoseDoesNotClaimCurrentWithoutRules(t *testing.T) {
	src := &fakeMediaIndexSource{manifest: perCellFoghornManifest(), response: &foghornpb.DiagnoseMediaIndexesResponse{}}
	var out bytes.Buffer
	if err := runMediaIndexDiagnose(t.Context(), &out, src, "operator-jwt", "foghorn-us", false, 7, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing was checked") || strings.Contains(out.String(), "is current") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestMediaIndexDiagnoseRefusesUnknownServiceAndTenantSessions(t *testing.T) {
	src := &fakeMediaIndexSource{manifest: perCellFoghornManifest(), response: sampleMediaIndexDiagnosis()}
	if err := runMediaIndexDiagnose(t.Context(), &bytes.Buffer{}, src, "operator-jwt", "foghorn-old", true, 7, false); err == nil {
		t.Error("a disabled Foghorn entry was accepted")
	}
	if err := runMediaIndexDiagnose(t.Context(), &bytes.Buffer{}, src, "", "", true, 7, false); err == nil {
		t.Error("a missing operator session was accepted")
	}
	if len(src.calls) != 0 {
		t.Errorf("refused requests reached %v", src.calls)
	}
}
