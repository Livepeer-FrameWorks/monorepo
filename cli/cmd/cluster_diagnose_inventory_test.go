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

type fakeInventoryDiagnosisSource struct {
	manifest *inventory.Manifest
	failing  string
	response *foghornpb.DiagnoseInventoryResponse
	calls    []string
}

func (f *fakeInventoryDiagnosisSource) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}

func (f *fakeInventoryDiagnosisSource) DiagnoseInventory(_ context.Context, entry string) (*foghornpb.DiagnoseInventoryResponse, error) {
	f.calls = append(f.calls, entry)
	if entry == f.failing {
		return nil, errors.New("cell unreachable")
	}
	return f.response, nil
}

func sampleInventoryDiagnosis() *foghornpb.DiagnoseInventoryResponse {
	return &foghornpb.DiagnoseInventoryResponse{
		AnsweringReplicaId: "foghorn-a",
		Replicas: []*foghornpb.InventoryReplicaDiagnosis{
			{ReplicaId: "foghorn-a", Answering: true, Pools: []*foghornpb.InventoryPoolStats{{Name: "inventory", MaxOpen: 3, Open: 3, InUse: 3, WaitCount: 41, WaitDurationMs: 9200}}},
			{ReplicaId: "foghorn-b", ReportAgeMs: 7000, Pools: []*foghornpb.InventoryPoolStats{{Name: "foreground", MaxOpen: 15, InUse: 2}}},
		},
		Nodes: []*foghornpb.InventoryNodeDiagnosis{
			{NodeId: "edge-1", ReplicaId: "foghorn-a", PresenceAgeMs: 28500, LastWriteKind: "diff", LastWriteResult: "failed", LastWriteError: "context deadline exceeded",
				Failures: []*foghornpb.InventoryFailureCount{{Kind: "commit_restart", Count: 2}, {Kind: "timeout", Count: 1}}, CommitRestartReplays: 4, CopiesHeld: 1200},
			{NodeId: "edge-2", ReplicaId: "foghorn-b", PresenceAgeMs: -1, CopiesHeld: 0},
		},
	}
}

func TestInventoryDiagnoseReadsEveryCell(t *testing.T) {
	src := &fakeInventoryDiagnosisSource{manifest: perCellFoghornManifest(), failing: "foghorn-eu", response: sampleInventoryDiagnosis()}
	var out bytes.Buffer
	err := runInventoryDiagnose(t.Context(), &out, src, "operator-jwt", "", false)
	if err == nil || !strings.Contains(err.Error(), "1 of 2") {
		t.Fatalf("error = %v, want one of two cells failed", err)
	}
	if !slices.Equal(src.calls, []string{"foghorn-eu", "foghorn-us"}) {
		t.Fatalf("calls = %v, want both enabled cells", src.calls)
	}
	for _, want := range []string{
		"cell unreachable",
		"replica foghorn-a (answering)",
		"inventory: in_use=3/3 open=3 idle=0 waits=41 wait_time=9.2s",
		"replica foghorn-b (report 7s old)",
		"edge-1 replica=foghorn-a presence_age=28.5s copies=1200 last_write=diff/failed",
		"failures=commit_restart:2,timeout:1 commit_restart_replays=4",
		`error="context deadline exceeded"`,
		"edge-2 replica=foghorn-b presence_age=never copies=0",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestInventoryDiagnoseOneCellAsJSON(t *testing.T) {
	src := &fakeInventoryDiagnosisSource{manifest: perCellFoghornManifest(), response: sampleInventoryDiagnosis()}
	var out bytes.Buffer
	if err := runInventoryDiagnose(t.Context(), &out, src, "operator-jwt", "foghorn-us", true); err != nil {
		t.Fatal(err)
	}
	var cells []struct {
		FoghornService string `json:"foghorn_service"`
		Diagnosis      struct {
			Nodes []struct {
				NodeID     string `json:"node_id"`
				CopiesHeld int    `json:"copies_held"`
			} `json:"nodes"`
		} `json:"diagnosis"`
	}
	if err := json.Unmarshal(out.Bytes(), &cells); err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 || cells[0].FoghornService != "foghorn-us" || len(cells[0].Diagnosis.Nodes) != 2 || cells[0].Diagnosis.Nodes[0].CopiesHeld != 1200 {
		t.Fatalf("cells = %+v", cells)
	}
}

func TestInventoryDiagnoseRefusesUnknownServiceAndTenantSessions(t *testing.T) {
	src := &fakeInventoryDiagnosisSource{manifest: perCellFoghornManifest(), response: sampleInventoryDiagnosis()}
	if err := runInventoryDiagnose(t.Context(), &bytes.Buffer{}, src, "operator-jwt", "foghorn-old", false); err == nil {
		t.Error("a disabled Foghorn entry was accepted")
	}
	if err := runInventoryDiagnose(t.Context(), &bytes.Buffer{}, src, "", "", false); err == nil {
		t.Error("a missing operator session was accepted")
	}
	if len(src.calls) != 0 {
		t.Errorf("refused requests reached %v", src.calls)
	}
}

func TestInventoryDiagnoseIsADiagnoseSubcommand(t *testing.T) {
	cmd := newClusterDiagnoseCmd()
	sub, _, err := cmd.Find([]string{"inventory"})
	if err != nil || sub.Name() != "inventory" {
		t.Fatalf("cluster diagnose inventory not registered: %v", err)
	}
}
