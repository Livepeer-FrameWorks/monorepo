package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

type fakePlaybackDiagnosis struct {
	manifest *inventory.Manifest
	asked    map[string]*foghornpb.DiagnosePlaybackRequest
	down     string
}

func (f *fakePlaybackDiagnosis) ResolveStream(_ context.Context, id string) (*commodorepb.DiagnoseStreamResponse, error) {
	return &commodorepb.DiagnoseStreamResponse{StreamId: "stream-1", PlaybackId: "pbabc", InternalName: "abc", TenantId: "tenant-1"}, nil
}
func (f *fakePlaybackDiagnosis) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}
func (f *fakePlaybackDiagnosis) DiagnosePlayback(_ context.Context, entry string, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	if f.asked == nil {
		f.asked = map[string]*foghornpb.DiagnosePlaybackRequest{}
	}
	f.asked[entry] = req
	if entry == f.down {
		return nil, errors.New("cell offline")
	}
	if entry == "foghorn-us" {
		return &foghornpb.DiagnosePlaybackResponse{Replicas: []string{"fh-us-1", "fh-us-2"}, RetentionSeconds: 86400,
			ReplicaErrors: []*foghornpb.PlaybackReplicaError{{Replica: "fh-us-3", Error: "unreachable"}},
			Counts: []*foghornpb.PlaybackOutcomeCount{
				{Replica: "fh-us-1", Stream: "live+abc", NodeId: "edge-us", Kind: "denial", Reason: "jwt-unknown-kid", Kid: "k-old", Count: 18},
				{Replica: "fh-us-2", Stream: "pbabc", NodeId: "edge-us", Kind: "use_grant", Reason: "play_rewrite", Count: 2},
			}}, nil
	}
	return &foghornpb.DiagnosePlaybackResponse{Replicas: []string{"fh-eu-1"}, RetentionSeconds: 86400, Counts: []*foghornpb.PlaybackOutcomeCount{
		{Replica: "fh-eu-1", Stream: "pbabc", NodeId: "edge-eu", Kind: "refusal", Reason: "owner_suspended", Count: 3},
	}}, nil
}

// The playback diagnosis asks every cell's Foghorn for the stream's names
// since the given time and prints refusals and denials by edge and reason,
// with key IDs, plus the replicas it could not read.
func TestPlaybackDiagnosisShowsRefusalsAndDenialsPerEdgeAndReason(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		src := &fakePlaybackDiagnosis{manifest: perCellFoghornManifest()}
		var out bytes.Buffer
		err := runPlaybackDiagnose(t.Context(), &out, src, "operator-jwt", "pbabc", time.Hour, "", jsonOutput)
		if err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("a replica that could not be read must make the read incomplete: %v", err)
		}
		if len(src.asked) != 2 {
			t.Fatalf("asked %v, want every cell's Foghorn", src.asked)
		}
		for entry, req := range src.asked {
			names := strings.Join(req.GetStreamNames(), ",")
			if !strings.Contains(names, "abc") || !strings.Contains(names, "pbabc") || req.GetSince() == nil || time.Since(req.GetSince().AsTime()) < 59*time.Minute {
				t.Fatalf("%s asked %v, want both stream names from an hour ago", entry, req)
			}
		}
		for _, want := range []string{"edge-us", "jwt-unknown-kid", "k-old", "18", "edge-eu", "owner_suspended", "use_grant", "fh-us-3", "unreachable"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("json=%t missing %q in:\n%s", jsonOutput, want, out.String())
			}
		}
	}
}

// A local-access context has no manifest: the context's own Foghorn endpoint
// is asked, as for the other diagnose commands.
func TestPlaybackDiagnosisWithoutManifestAsksTheContextFoghorn(t *testing.T) {
	src := &fakePlaybackDiagnosis{down: "none"}
	var out bytes.Buffer
	if err := runPlaybackDiagnose(t.Context(), &out, src, "operator-jwt", "", time.Hour, "", false); err != nil {
		t.Fatalf("local context: %v", err)
	}
	if _, asked := src.asked[""]; !asked || len(src.asked) != 1 {
		t.Fatalf("asked %v, want the context's default Foghorn", src.asked)
	}
}

func TestPlaybackDiagnosisKeepsOtherCellsWhenOneIsDown(t *testing.T) {
	src := &fakePlaybackDiagnosis{manifest: perCellFoghornManifest(), down: "foghorn-us"}
	var out bytes.Buffer
	err := runPlaybackDiagnose(t.Context(), &out, src, "operator-jwt", "", 15*time.Minute, "", false)
	if err == nil || !strings.Contains(out.String(), "owner_suspended") || !strings.Contains(out.String(), "cell offline") {
		t.Fatalf("lost the healthy cell's counts: %v\n%s", err, out.String())
	}
	for _, req := range src.asked {
		if len(req.GetStreamNames()) != 0 {
			t.Fatalf("no --stream must read every stream, asked %v", req)
		}
	}
}
