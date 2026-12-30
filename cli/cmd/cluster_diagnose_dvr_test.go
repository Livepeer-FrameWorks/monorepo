package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"google.golang.org/protobuf/proto"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

type fakeDVRDiagnosisSource struct {
	resolved    *commodorepb.ResolveDVRHashResponse
	resolveErr  error
	resolveJWT  string
	manifest    *inventory.Manifest
	diagnosis   *foghornpb.DiagnoseDVRResponse
	diagnoseErr error
	entries     []string
	diagnoseJWT string

	refinalized   *foghornpb.RefinalizeDVRResponse
	refinalizeErr error
	calls         []string
	refinalizeJWT string

	reset    *foghornpb.ResetFailedDVRChaptersResponse
	resetReq *foghornpb.ResetFailedDVRChaptersRequest
	resetJWT string
}

func (f *fakeDVRDiagnosisSource) ResetFailedDVRChapters(ctx context.Context, entry string, req *foghornpb.ResetFailedDVRChaptersRequest) (*foghornpb.ResetFailedDVRChaptersResponse, error) {
	f.calls = append(f.calls, "reset@"+entry)
	f.resetReq = req
	f.resetJWT = ctxkeys.GetJWTToken(ctx)
	return f.reset, nil
}

func (f *fakeDVRDiagnosisSource) RefinalizeDVR(ctx context.Context, entry, _ string) (*foghornpb.RefinalizeDVRResponse, error) {
	f.calls = append(f.calls, "refinalize@"+entry)
	f.refinalizeJWT = ctxkeys.GetJWTToken(ctx)
	return f.refinalized, f.refinalizeErr
}

func (f *fakeDVRDiagnosisSource) ResolveDVRHash(ctx context.Context, _ string) (*commodorepb.ResolveDVRHashResponse, error) {
	f.resolveJWT = ctxkeys.GetJWTToken(ctx)
	return f.resolved, f.resolveErr
}

func (f *fakeDVRDiagnosisSource) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}

func (f *fakeDVRDiagnosisSource) DiagnoseDVR(ctx context.Context, entry, _ string) (*foghornpb.DiagnoseDVRResponse, error) {
	f.entries = append(f.entries, entry)
	f.calls = append(f.calls, "diagnose@"+entry)
	f.diagnoseJWT = ctxkeys.GetJWTToken(ctx)
	return f.diagnosis, f.diagnoseErr
}

func perCellFoghornManifest() *inventory.Manifest {
	return &inventory.Manifest{Services: map[string]inventory.ServiceConfig{
		"foghorn-eu":  {Enabled: true, Deploy: "foghorn", Clusters: []string{"media-eu"}},
		"foghorn-us":  {Enabled: true, Deploy: "foghorn", Cluster: "media-us"},
		"foghorn-old": {Enabled: false, Deploy: "foghorn", Clusters: []string{"media-eu"}},
		"commodore":   {Enabled: true},
	}}
}

func sampleDVRDiagnosis() *foghornpb.DiagnoseDVRResponse {
	return &foghornpb.DiagnoseDVRResponse{
		Recording: &foghornpb.DVRRecordingDiagnosis{DvrHash: "dvrhash1", Status: "recording", StorageLocation: "local", SyncStatus: "failed", SyncError: "s3 timeout", StreamInternalName: "live+abc"},
		Segments: &foghornpb.DVRSegmentSummary{
			Count: 3, FirstMediaStartMs: 0, LastMediaEndMs: 18000,
			ByStatus: []*foghornpb.DVRSegmentStatusCount{{Status: "uploaded", Count: 2}, {Status: "lost_local", Count: 1}},
			Gaps:     []*foghornpb.DVRSegmentGap{{StartMs: 6000, EndMs: 12000, NextSequence: 3}},
			GapCount: 1,
		},
		Chapters: []*foghornpb.DVRChapterDiagnosis{
			{ChapterId: "ch-1", State: "finalizing", StartMs: 0, EndMs: 3600000, FinalizeAttempts: 2, FinalizeJobId: "chapter-finalize-v2-2-ch-1", FinalizeNodeId: "edge-1", LastFailureReason: "source missing"},
			{ChapterId: "ch-0", State: "frozen", PlaybackArtifactHash: "chpb0", PlaybackSyncStatus: "synced", PlaybackDtshSynced: proto.Bool(true), PlaybackDtshVersion: proto.Int64(4), PlaybackDtshStatus: "synced"},
			{ChapterId: "ch-2", State: "finalized", PlaybackArtifactHash: "chpb2", PlaybackSyncStatus: "pending", PlaybackDtshSynced: proto.Bool(false)},
			// A Foghorn that predates the playback index fields reports none of them.
			{ChapterId: "ch-3", State: "reclaimed", PlaybackArtifactHash: "chpb3"},
			{ChapterId: "ch-4", State: "reclaimed", StartMs: 360000, EndMs: 420000, ActualMediaStartMs: proto.Int64(364242), ActualMediaEndMs: proto.Int64(388242),
				LeftOutSegments: []*foghornpb.DVRChapterLeftOutSegment{{Sequence: 5, SegmentName: "seg5", MediaStartMs: 388242, MediaEndMs: 412242, Status: "reclaimed"}}, LeftOutCount: 3},
		},
		PendingFinalize: []*foghornpb.DVRPendingFinalize{{ChapterId: "ch-1", State: "finalizing", FinalizeAttempts: 2, FinalizeJobId: "chapter-finalize-v2-2-ch-1"}},
	}
}

func TestRunDVRDiagnoseRoutesToOriginCellEntry(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:  &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: "tenant-a", OriginClusterId: "media-eu"},
		manifest:  perCellFoghornManifest(),
		diagnosis: sampleDVRDiagnosis(),
	}
	var buf bytes.Buffer
	if err := runDVRDiagnose(context.Background(), &buf, src, "operator-jwt", "dvrhash1", "", false, dvrRepair{}); err != nil {
		t.Fatal(err)
	}
	if len(src.entries) != 1 || src.entries[0] != "foghorn-eu" {
		t.Fatalf("diagnosed entries = %v, want [foghorn-eu]", src.entries)
	}
	if src.diagnoseJWT != "operator-jwt" {
		t.Fatalf("DiagnoseDVR context JWT = %q, want the operator session", src.diagnoseJWT)
	}
	if src.resolveJWT != "" {
		t.Fatalf("ResolveDVRHash carried JWT %q; it runs under the service token", src.resolveJWT)
	}
	out := buf.String()
	for _, want := range []string{
		"DVR dvrhash1 on foghorn-eu",
		"origin_cluster=media-eu",
		`sync_error="s3 timeout"`,
		"by status: uploaded=2 lost_local=1",
		"6000-12000 ms (6000 ms) before sequence 3",
		"ch-1 state=finalizing [0,3600000) attempts=2 job=chapter-finalize-v2-2-ch-1 node=edge-1",
		`last_failure="source missing"`,
		"Finalize queue (1)",
		"ch-0 state=frozen [0,0) attempts=0 artifact=chpb0 sync=synced index=stored(v4)/synced",
		"ch-2 state=finalized [0,0) attempts=0 artifact=chpb2 sync=pending index=missing",
		"ch-3 state=reclaimed [0,0) attempts=0 artifact=chpb3 sync=- index=unreported",
		"ch-4 state=reclaimed [360000,420000) attempts=0 media=[364242,388242) left_out=5(reclaimed),+2 more",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// A recording has no index of its own; its row's index columns are never set.
	if strings.Contains(out, "dtsh_synced=") {
		t.Errorf("recording reports an index state of its own:\n%s", out)
	}
}

func TestRunDVRDiagnoseJSON(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:  &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: "tenant-a", OriginClusterId: "media-us"},
		manifest:  perCellFoghornManifest(),
		diagnosis: sampleDVRDiagnosis(),
	}
	var buf bytes.Buffer
	if err := runDVRDiagnose(context.Background(), &buf, src, "jwt", "dvrhash1", "", true, dvrRepair{}); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		FoghornService  string `json:"foghorn_service"`
		OriginClusterID string `json:"origin_cluster_id"`
		Diagnosis       struct {
			Segments struct {
				GapCount string `json:"gap_count"`
			} `json:"segments"`
			PendingFinalize []map[string]any `json:"pending_finalize"`
		} `json:"diagnosis"`
	}
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("json: %v\n%s", err, buf.String())
	}
	if decoded.FoghornService != "foghorn-us" || decoded.OriginClusterID != "media-us" || decoded.Diagnosis.Segments.GapCount != "1" || len(decoded.Diagnosis.PendingFinalize) != 1 {
		t.Fatalf("decoded = %+v", decoded)
	}
}

func TestRunDVRDiagnoseServiceOverrideAndRefusals(t *testing.T) {
	base := func() *fakeDVRDiagnosisSource {
		return &fakeDVRDiagnosisSource{
			resolved:  &commodorepb.ResolveDVRHashResponse{Found: true, OriginClusterId: "media-eu"},
			manifest:  perCellFoghornManifest(),
			diagnosis: sampleDVRDiagnosis(),
		}
	}

	src := base()
	if err := runDVRDiagnose(context.Background(), &bytes.Buffer{}, src, "jwt", "dvrhash1", "foghorn-us", false, dvrRepair{}); err != nil {
		t.Fatal(err)
	}
	if src.entries[0] != "foghorn-us" {
		t.Fatalf("--service ignored: %v", src.entries)
	}

	for _, tc := range []struct {
		name    string
		mutate  func(*fakeDVRDiagnosisSource)
		jwt     string
		service string
		want    string
	}{
		{name: "no operator session", jwt: "", want: "platform-operator session"},
		{name: "unknown hash", jwt: "jwt", mutate: func(s *fakeDVRDiagnosisSource) { s.resolved = &commodorepb.ResolveDVRHashResponse{} }, want: "no DVR recording"},
		{name: "commodore error", jwt: "jwt", mutate: func(s *fakeDVRDiagnosisSource) { s.resolveErr = errors.New("unavailable") }, want: "resolve DVR hash"},
		{name: "disabled entry override", jwt: "jwt", service: "foghorn-old", want: "not an enabled Foghorn entry"},
		{name: "no entry serves cluster", jwt: "jwt", mutate: func(s *fakeDVRDiagnosisSource) { s.resolved.OriginClusterId = "media-ap" }, want: `cluster "media-ap"`},
		{name: "foghorn error", jwt: "jwt", mutate: func(s *fakeDVRDiagnosisSource) { s.diagnoseErr = errors.New("permission denied") }, want: "diagnose DVR on foghorn-eu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := base()
			if tc.mutate != nil {
				tc.mutate(src)
			}
			err := runDVRDiagnose(context.Background(), &bytes.Buffer{}, src, tc.jwt, "dvrhash1", tc.service, false, dvrRepair{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestRunDVRDiagnoseReadsFoghornRowWithoutCatalogRecordOnNamedService(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:  &commodorepb.ResolveDVRHashResponse{},
		manifest:  perCellFoghornManifest(),
		diagnosis: sampleDVRDiagnosis(),
	}
	src.diagnosis.Recording.Status = "deleted"
	src.diagnosis.Recording.TenantId = "tenant-from-foghorn"
	var out bytes.Buffer
	if err := runDVRDiagnose(context.Background(), &out, src, "jwt", "dvrhash1", "foghorn-eu", false, dvrRepair{}); err != nil {
		t.Fatal(err)
	}
	if len(src.entries) != 1 || src.entries[0] != "foghorn-eu" {
		t.Fatalf("entries = %v", src.entries)
	}
	for _, want := range []string{"no catalog record", "tenant=tenant-from-foghorn", "status=deleted"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, repair := range []dvrRepair{{Refinalize: true}, {ResetFailedChapters: true}} {
		err := runDVRDiagnose(context.Background(), &bytes.Buffer{}, src, "jwt", "dvrhash1", "foghorn-eu", false, repair)
		if err == nil || !strings.Contains(err.Error(), "no DVR recording") {
			t.Fatalf("repair %+v without a catalog record: err = %v", repair, err)
		}
	}
}

func TestFoghornEntryForDVR(t *testing.T) {
	single := &inventory.Manifest{Services: map[string]inventory.ServiceConfig{"foghorn": {Enabled: true}}}
	for _, tc := range []struct {
		name     string
		manifest *inventory.Manifest
		origin   string
		want     string
		wantErr  string
	}{
		{name: "local access has no manifest", manifest: nil, origin: "media-eu", want: ""},
		{name: "single unassigned entry serves any cluster", manifest: single, origin: "media-eu", want: "foghorn"},
		{name: "single unassigned entry without origin", manifest: single, origin: "", want: "foghorn"},
		{name: "clusters list", manifest: perCellFoghornManifest(), origin: "media-eu", want: "foghorn-eu"},
		{name: "cluster shorthand", manifest: perCellFoghornManifest(), origin: "media-us", want: "foghorn-us"},
		{name: "no origin with several cells", manifest: perCellFoghornManifest(), origin: "", wantErr: "no origin cluster"},
		{name: "ambiguous", manifest: &inventory.Manifest{Services: map[string]inventory.ServiceConfig{
			"foghorn-a": {Enabled: true, Deploy: "foghorn", Clusters: []string{"media-eu"}},
			"foghorn-b": {Enabled: true, Deploy: "foghorn", Clusters: []string{"media-eu"}},
		}}, origin: "media-eu", wantErr: "pass --service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := foghornEntryForDVR(tc.manifest, tc.origin, "")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("entry = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestClusterDiagnoseRegistersDVRSubcommand(t *testing.T) {
	cmd, args, err := newClusterDiagnoseCmd().Find([]string{"dvr", "dvrhash1"})
	if err != nil || cmd.Name() != "dvr" || len(args) != 1 || cmd.Flags().Lookup("service") == nil {
		t.Fatalf("dvr subcommand: %v %v %v", cmd, args, err)
	}
	parent, _, err := newClusterDiagnoseCmd().Find([]string{"network"})
	if err != nil || parent.Name() != "diagnose" {
		t.Fatalf("existing components must still reach the parent: %v %v", parent, err)
	}
}

// --refinalize asks the recording's origin cell to finalize it again under the
// operator session, then reports the recording as it is afterwards. A refused
// refinalization stops before the report.
func TestRunDVRDiagnoseRefinalizesOnTheOriginCellFirst(t *testing.T) {
	src := &fakeDVRDiagnosisSource{
		resolved:    &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: "tenant-a", OriginClusterId: "media-eu"},
		manifest:    perCellFoghornManifest(),
		diagnosis:   sampleDVRDiagnosis(),
		refinalized: &foghornpb.RefinalizeDVRResponse{Status: "completed", UploadedSegments: 2},
	}
	var buf bytes.Buffer
	if err := runDVRDiagnose(context.Background(), &buf, src, "operator-jwt", "dvrhash1", "", false, dvrRepair{Refinalize: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(src.calls, ",") != "refinalize@foghorn-eu,diagnose@foghorn-eu" {
		t.Fatalf("calls = %v, want refinalize then diagnose on foghorn-eu", src.calls)
	}
	if src.refinalizeJWT != "operator-jwt" {
		t.Fatalf("RefinalizeDVR context JWT = %q, want the operator session", src.refinalizeJWT)
	}
	if out := buf.String(); !strings.Contains(out, "Refinalized: status=completed uploaded_segments=2 lost_segments=0") {
		t.Fatalf("output missing the refinalization result:\n%s", out)
	}

	var jsonOut bytes.Buffer
	src.calls = nil
	if err := runDVRDiagnose(context.Background(), &jsonOut, src, "operator-jwt", "dvrhash1", "", true, dvrRepair{Refinalize: true}); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Refinalized struct {
			Status           string `json:"status"`
			UploadedSegments int    `json:"uploaded_segments"`
		} `json:"refinalized"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil || decoded.Refinalized.Status != "completed" || decoded.Refinalized.UploadedSegments != 2 {
		t.Fatalf("json refinalized = %+v, %v\n%s", decoded.Refinalized, err, jsonOut.String())
	}

	refused := &fakeDVRDiagnosisSource{
		resolved:      &commodorepb.ResolveDVRHashResponse{Found: true, OriginClusterId: "media-eu"},
		manifest:      perCellFoghornManifest(),
		diagnosis:     sampleDVRDiagnosis(),
		refinalizeErr: errors.New("recording is completed"),
	}
	err := runDVRDiagnose(context.Background(), &bytes.Buffer{}, refused, "operator-jwt", "dvrhash1", "", false, dvrRepair{Refinalize: true})
	if err == nil || !strings.Contains(err.Error(), "refinalize DVR on foghorn-eu") {
		t.Fatalf("refused refinalization: %v", err)
	}
	if len(refused.entries) != 0 {
		t.Fatalf("diagnosed %v after a refused refinalization", refused.entries)
	}
}

// A chapter whose published media lacks stored segments the ledger cannot
// rebuild it with is shown with the reason and the command that adds them.
func TestDVRDiagnosisShowsChaptersAwaitingASplice(t *testing.T) {
	d := &foghornpb.DiagnoseDVRResponse{
		Recording: &foghornpb.DVRRecordingDiagnosis{DvrHash: "dvr"},
		Segments:  &foghornpb.DVRSegmentSummary{},
		Chapters: []*foghornpb.DVRChapterDiagnosis{{
			ChapterId: "chapter-1", State: "frozen", SegmentCount: 1,
			SpliceReason:   "1 segments its published media holds are no longer in storage",
			SpliceSegments: []string{"a_2.ts", "a_3.ts"},
		}, {ChapterId: "chapter-2", State: "finalized"}},
	}
	var out bytes.Buffer
	renderDVRDiagnosis(&out, &commodorepb.ResolveDVRHashResponse{Found: true}, "foghorn-eu", d)
	want := "    lacks 2 stored segments only a splice adds (asset restore-segments): 1 segments its published media holds are no longer in storage\n"
	if !strings.Contains(out.String(), want) || strings.Count(out.String(), "only a splice adds") != 1 {
		t.Fatalf("diagnosis does not show exactly chapter-1 awaiting a splice:\n%s", out.String())
	}
}
