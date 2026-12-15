package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	supportTestTenant   = "11111111-1111-4111-8111-111111111111"
	supportTestStreamA  = "aaaaaaaa-0000-4000-8000-000000000001"
	supportTestStreamB  = "aaaaaaaa-0000-4000-8000-000000000002"
	supportTestStreamC  = "aaaaaaaa-0000-4000-8000-000000000003"
	supportTestJWT      = "operator.jwt"
	supportTestDBSecret = "postgres://acme:hunter2@db.internal/acme"
	supportTestBilling  = "invoices-private@acme.test"
)

var supportTestNow = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

type fakeSupportSource struct {
	calls          []string
	lookupEmail    string
	lookupErr      error
	recordErr      error
	recorded       []string
	streamPages    []*commodorepb.AdminListTenantStreamsResponse
	streamRequests []*commodorepb.AdminListTenantStreamsRequest
	manifest       *inventory.Manifest
	runtime        map[string]*foghornpb.DiagnoseStreamResponse
	runtimeErr     map[string]error
	runtimeEntries []string
	playback       *foghornpb.DiagnosePlaybackResponse
	playbackReqs   []*foghornpb.DiagnosePlaybackRequest
	runtimeHook    func(context.Context) error
	playbackHook   func(context.Context) error
	mu             sync.Mutex
}

func (f *fakeSupportSource) LookupUserByEmail(_ context.Context, email string) (*commodorepb.AdminLookupUserByEmailResponse, error) {
	f.calls = append(f.calls, "lookup")
	f.lookupEmail = email
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	return &commodorepb.AdminLookupUserByEmailResponse{UserId: "user-1", TenantId: supportTestTenant, Email: email, Role: "owner"}, nil
}

func (f *fakeSupportSource) RecordSupportRead(_ context.Context, tenantID string) error {
	f.calls = append(f.calls, "record")
	f.recorded = append(f.recorded, tenantID)
	return f.recordErr
}

func (f *fakeSupportSource) GetTenant(context.Context, string) (*quartermasterpb.GetTenantResponse, error) {
	f.calls = append(f.calls, "tenant")
	url := supportTestDBSecret
	return &quartermasterpb.GetTenantResponse{Tenant: &quartermasterpb.Tenant{Id: supportTestTenant, Name: "Acme Corp", DeploymentTier: "standard", DatabaseUrl: &url, IsActive: true}}, nil
}

func (f *fakeSupportSource) GetSubscription(context.Context, string) (*purserpb.GetSubscriptionResponse, error) {
	f.calls = append(f.calls, "subscription")
	return &purserpb.GetSubscriptionResponse{Subscription: &purserpb.TenantSubscription{TenantId: supportTestTenant, TierId: "tier-pro", Status: "active", BillingEmail: supportTestBilling, BillingModel: "prepaid"}}, nil
}

func (f *fakeSupportSource) GetBillingTier(context.Context, string) (*purserpb.BillingTier, error) {
	f.calls = append(f.calls, "tier")
	return &purserpb.BillingTier{Id: "tier-pro", TierName: "pro", DisplayName: "Pro"}, nil
}

func (f *fakeSupportSource) ListTenantStreams(_ context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	f.calls = append(f.calls, "streams")
	f.streamRequests = append(f.streamRequests, req)
	if len(f.streamPages) == 0 {
		return &commodorepb.AdminListTenantStreamsResponse{TenantId: req.GetTenantId()}, nil
	}
	page := f.streamPages[0]
	f.streamPages = f.streamPages[1:]
	return page, nil
}

func (f *fakeSupportSource) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}

func (f *fakeSupportSource) DiagnoseStream(ctx context.Context, entry string, req *foghornpb.DiagnoseStreamRequest) (*foghornpb.DiagnoseStreamResponse, error) {
	f.mu.Lock()
	f.runtimeEntries = append(f.runtimeEntries, entry+"/"+req.GetInternalName())
	f.mu.Unlock()
	if f.runtimeHook != nil {
		if err := f.runtimeHook(ctx); err != nil {
			return nil, err
		}
	}
	if err := f.runtimeErr[req.GetInternalName()]; err != nil {
		return nil, err
	}
	if r := f.runtime[req.GetInternalName()]; r != nil {
		return r, nil
	}
	return &foghornpb.DiagnoseStreamResponse{TenantId: req.GetTenantId(), StreamId: req.GetStreamId()}, nil
}

func (f *fakeSupportSource) DiagnosePlayback(ctx context.Context, _ string, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	f.mu.Lock()
	f.playbackReqs = append(f.playbackReqs, req)
	f.mu.Unlock()
	if f.playbackHook != nil {
		if err := f.playbackHook(ctx); err != nil {
			return nil, err
		}
	}
	if f.playback == nil {
		return &foghornpb.DiagnosePlaybackResponse{}, nil
	}
	return f.playback, nil
}

func supportTestSource() *fakeSupportSource {
	created := timestamppb.New(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	return &fakeSupportSource{
		streamPages: []*commodorepb.AdminListTenantStreamsResponse{
			{TenantId: supportTestTenant, HasMore: true, Streams: []*commodorepb.TenantStreamEntry{
				{StreamId: supportTestStreamA, InternalName: "live_a", Title: "Main stage", PlaybackId: "pb-a", IngestMode: "push", ActiveClusterId: "media-eu-1", LastClusterId: "media-eu-1", NodeId: "edge-eu-1", ClaimUpdatedAt: "2026-12-09 09:59:30", CreatedAt: created},
				{StreamId: supportTestStreamB, InternalName: "live_b", Title: "Backup", PlaybackId: "pb-b", IngestMode: "push", LastClusterId: "media-eu-1", CreatedAt: created},
			}},
			{TenantId: supportTestTenant, Streams: []*commodorepb.TenantStreamEntry{
				{StreamId: supportTestStreamC, InternalName: "live_c", Title: "Spare", PlaybackId: "pb-c", IngestMode: "pull", CreatedAt: created},
			}},
		},
		runtime: map[string]*foghornpb.DiagnoseStreamResponse{
			"live_a": {SessionCount: 2, Sessions: []*foghornpb.StreamIngestDiagnosis{
				{Id: "sess-a2", NodeId: "edge-eu-1", ClusterId: "media-eu-1", ProjectionState: "active", StartedAt: "2026-12-09 09:31:00+00"},
				{Id: "sess-a1", NodeId: "edge-eu-2", ClusterId: "media-eu-1", ProjectionState: "active", StartedAt: "2026-12-09 08:00:00+00", EndedAt: "2026-12-09 09:30:00+00", EndedReason: "node_lost"},
			}},
			"live_b": {SessionCount: 3, Sessions: []*foghornpb.StreamIngestDiagnosis{
				{Id: "sess-b3", NodeId: "edge-eu-2", ClusterId: "media-eu-1", ProjectionState: "active", StartedAt: "2026-12-09 07:00:00+00", EndedAt: "2026-12-09 07:10:00+00", EndedReason: "node_lost"},
				{Id: "sess-b2", NodeId: "edge-eu-1", ClusterId: "media-eu-1", ProjectionState: "active", StartedAt: "2026-12-08 07:00:00+00", EndedAt: "2026-12-08 08:00:00+00", EndedReason: "publisher_disconnect"},
				{Id: "sess-b1", NodeId: "edge-eu-1", ClusterId: "media-eu-1", ProjectionState: "active", StartedAt: "2026-12-07 07:00:00+00", EndedAt: "2026-12-07 08:00:00+00", EndedReason: "publisher_disconnect"},
			}},
		},
		playback: &foghornpb.DiagnosePlaybackResponse{Replicas: []string{"foghorn-1"}, Counts: []*foghornpb.PlaybackOutcomeCount{
			{Replica: "foghorn-1", Stream: "live+live_a", NodeId: "edge-eu-1", Kind: "refusal", Reason: "offline", Count: 7, Last: timestamppb.New(time.Date(2026, 12, 9, 9, 30, 30, 0, time.UTC))},
			{Replica: "foghorn-1", Stream: "pb-b", NodeId: "edge-eu-2", Kind: "denial", Reason: "token_expired", Kid: "k1", Count: 2, Last: timestamppb.New(time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC))},
			{Replica: "foghorn-1", Stream: "live+other_tenant_stream", NodeId: "edge-eu-1", Kind: "refusal", Reason: "offline", Count: 99},
		}},
	}
}

func supportTestOptions(jsonOut bool) supportTenantOptions {
	return supportTenantOptions{Since: 24 * time.Hour, Sessions: 2, JSON: jsonOut, Now: func() time.Time { return supportTestNow }}
}

const supportTestExpectedText = `Tenant Acme Corp
  tenant_id=11111111-1111-4111-8111-111111111111 resolved_from=owner@acme.test
  deployment_tier=standard billing_tier=pro (Pro) subscription=active billing_model=prepaid

Streams (3)
  live_a "Main stage" stream_id=aaaaaaaa-0000-4000-8000-000000000001 playback_id=pb-a ingest=push
    state=live session=sess-a2 node=edge-eu-1 cluster=media-eu-1 started=2026-12-09 09:31:00+00
    claim cluster=media-eu-1 node=edge-eu-1 renewed=2026-12-09 09:59:30 (lease observation)
    recent ended sessions (1 of 2 recorded):
      ended=2026-12-09 09:30:00+00 reason=node_lost node=edge-eu-2 cluster=media-eu-1 session=sess-a1
  live_b "Backup" stream_id=aaaaaaaa-0000-4000-8000-000000000002 playback_id=pb-b ingest=push
    state=offline last_cluster=media-eu-1
    recent ended sessions (2 of 3 recorded):
      ended=2026-12-09 07:10:00+00 reason=node_lost node=edge-eu-2 cluster=media-eu-1 session=sess-b3
      ended=2026-12-08 08:00:00+00 reason=publisher_disconnect node=edge-eu-1 cluster=media-eu-1 session=sess-b2
  live_c "Spare" stream_id=aaaaaaaa-0000-4000-8000-000000000003 playback_id=pb-c ingest=pull
    state=offline (no ingest recorded)

Viewer failures since 2026-12-08T10:00:00Z (Foghorn counts in memory per replica, kept 24h)
  live_a edge=edge-eu-1 refusal reason=offline count=7 last=2026-12-09T09:30:30Z
  live_b edge=edge-eu-2 denial reason=token_expired kid=k1 count=2 last=2026-12-09T08:00:00Z
`

func TestSupportTenantTextOutput(t *testing.T) {
	src := supportTestSource()
	var out bytes.Buffer
	if err := runSupportTenant(t.Context(), &out, src, supportTestJWT, "owner@acme.test", supportTestOptions(false)); err != nil {
		t.Fatalf("err=%v\n%s", err, out.String())
	}
	if out.String() != supportTestExpectedText {
		t.Fatalf("output mismatch\n--- got ---\n%s\n--- want ---\n%s", out.String(), supportTestExpectedText)
	}
	if len(src.streamRequests) != 2 || src.streamRequests[1].GetAfterStreamId() != supportTestStreamB {
		t.Fatalf("stream pages=%v", src.streamRequests)
	}
	if got := strings.Join(slices.Sorted(slices.Values(src.runtimeEntries)), ","); got != "/live_a,/live_b" {
		t.Fatalf("runtime reads=%s; a stream without a recorded cluster has no Foghorn ledger to read", got)
	}
	if len(src.playbackReqs) != 1 {
		t.Fatalf("playback reads=%d", len(src.playbackReqs))
	}
	names := strings.Join(src.playbackReqs[0].GetStreamNames(), ",")
	if names != "live_a,pb-a,live_b,pb-b,live_c,pb-c" || !src.playbackReqs[0].GetSince().AsTime().Equal(supportTestNow.Add(-24*time.Hour)) {
		t.Fatalf("playback request=%v", src.playbackReqs[0])
	}
}

func TestSupportTenantResolvesEmailOrUUID(t *testing.T) {
	src := supportTestSource()
	if err := runSupportTenant(t.Context(), &bytes.Buffer{}, src, supportTestJWT, "  Owner@Acme.test ", supportTestOptions(false)); err != nil {
		t.Fatal(err)
	}
	if src.lookupEmail != "Owner@Acme.test" || len(src.recorded) != 1 || src.recorded[0] != supportTestTenant {
		t.Fatalf("email lookup=%q recorded=%v", src.lookupEmail, src.recorded)
	}
	if src.calls[0] != "lookup" || src.calls[1] != "record" {
		t.Fatalf("calls=%v; the access record must precede every tenant read", src.calls)
	}

	src = supportTestSource()
	var out bytes.Buffer
	if err := runSupportTenant(t.Context(), &out, src, supportTestJWT, strings.ToUpper(supportTestTenant), supportTestOptions(false)); err != nil {
		t.Fatal(err)
	}
	if src.lookupEmail != "" || src.recorded[0] != supportTestTenant || src.calls[0] != "record" {
		t.Fatalf("UUID target called lookup=%q recorded=%v calls=%v", src.lookupEmail, src.recorded, src.calls)
	}
	if strings.Contains(out.String(), "resolved_from") {
		t.Fatalf("UUID target printed an email resolution:\n%s", out.String())
	}

	for _, target := range []string{"acme", "", "not-a-uuid-or-email", "@"} {
		src = supportTestSource()
		if err := runSupportTenant(t.Context(), &bytes.Buffer{}, src, supportTestJWT, target, supportTestOptions(false)); err == nil || len(src.calls) != 0 {
			t.Errorf("target %q: err=%v calls=%v", target, err, src.calls)
		}
	}

	src = supportTestSource()
	src.lookupErr = errors.New("rpc error: code = NotFound desc = no user has email nobody@acme.test")
	if err := runSupportTenant(t.Context(), &bytes.Buffer{}, src, supportTestJWT, "nobody@acme.test", supportTestOptions(false)); err == nil || len(src.recorded) != 0 {
		t.Fatalf("unknown email: err=%v recorded=%v", err, src.recorded)
	}

	src = supportTestSource()
	if err := runSupportTenant(t.Context(), &bytes.Buffer{}, src, "", supportTestTenant, supportTestOptions(false)); err == nil || len(src.calls) != 0 {
		t.Fatalf("no operator session: err=%v calls=%v", err, src.calls)
	}
}

func TestSupportTenantStopsWhenAccessRecordFails(t *testing.T) {
	src := supportTestSource()
	src.recordErr = errors.New("record diagnostic access: unavailable")
	var out bytes.Buffer
	if err := runSupportTenant(t.Context(), &out, src, supportTestJWT, supportTestTenant, supportTestOptions(false)); err == nil {
		t.Fatal("a failed access record did not stop the command")
	}
	if strings.Join(src.calls, ",") != "record" || out.Len() != 0 {
		t.Fatalf("calls=%v output=%q", src.calls, out.String())
	}
}

func TestSupportTenantRedactsSecrets(t *testing.T) {
	for _, jsonOut := range []bool{false, true} {
		src := supportTestSource()
		var out bytes.Buffer
		if err := runSupportTenant(t.Context(), &out, src, supportTestJWT, "owner@acme.test", supportTestOptions(jsonOut)); err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"hunter2", supportTestDBSecret, supportTestBilling, "invoices-private", supportTestJWT, "other_tenant_stream"} {
			if strings.Contains(out.String(), secret) {
				t.Errorf("json=%t output contains %q:\n%s", jsonOut, secret, out.String())
			}
		}
		if strings.Count(out.String(), "@") != 1 || !strings.Contains(out.String(), "owner@acme.test") {
			t.Errorf("json=%t output must hold only the typed email:\n%s", jsonOut, out.String())
		}
	}
}

func TestSupportTenantJSONOutput(t *testing.T) {
	src := supportTestSource()
	var out bytes.Buffer
	if err := runSupportTenant(t.Context(), &out, src, supportTestJWT, supportTestTenant, supportTestOptions(true)); err != nil {
		t.Fatal(err)
	}
	var report supportTenantReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if report.TenantID != supportTestTenant || report.Name != "Acme Corp" || report.BillingTier != "pro" || len(report.Streams) != 3 {
		t.Fatalf("report=%+v", report)
	}
	a := report.Streams[0]
	if a.State != "live" || a.CurrentSession == nil || a.CurrentSession.ID != "sess-a2" || a.CurrentSession.NodeID != "edge-eu-1" ||
		len(a.RecentEnded) != 1 || a.RecentEnded[0].Reason != "node_lost" || a.RecentEnded[0].EndedAt != "2026-12-09 09:30:00+00" {
		t.Fatalf("stream a=%+v", a)
	}
	if report.Streams[2].State != "offline" || len(report.ViewerFailures) != 2 || report.ViewerFailures[0].Stream != "live_a" {
		t.Fatalf("report=%+v", report)
	}
}

func TestSupportTenantReportsUnreadableCells(t *testing.T) {
	src := supportTestSource()
	src.runtimeErr = map[string]error{"live_a": errors.New("foghorn unavailable")}
	var out bytes.Buffer
	err := runSupportTenant(t.Context(), &out, src, supportTestJWT, supportTestTenant, supportTestOptions(false))
	if err == nil {
		t.Fatal("an unreadable cell did not make the command fail")
	}
	want := "    state=unknown (ingest ledger unavailable: foghorn unavailable)\n    claim cluster=media-eu-1 node=edge-eu-1 renewed=2026-12-09 09:59:30 (lease observation)\n"
	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "live_b \"Backup\"") {
		t.Fatalf("output did not keep the other streams and the claim:\n%s", out.String())
	}
}

// The tenant identity is printed before the ingest ledgers are read, so an
// operator sees output while a slow Foghorn is still being asked.
func TestSupportTenantPrintsIdentityBeforeReadingLedgers(t *testing.T) {
	src := supportTestSource()
	reading := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	src.runtimeHook = func(ctx context.Context) error {
		once.Do(func() { close(reading) })
		select {
		case <-release:
		case <-ctx.Done():
		}
		return errors.New("foghorn did not answer")
	}
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- runSupportTenant(t.Context(), out, src, supportTestJWT, supportTestTenant, supportTestOptions(false))
	}()
	select {
	case <-reading:
	case <-time.After(10 * time.Second):
		t.Fatal("the ingest ledger was never read")
	}
	printed := out.String()
	close(release)
	<-done
	if !strings.HasPrefix(printed, "Tenant Acme Corp\n") || !strings.Contains(printed, "billing_tier=pro (Pro)") {
		t.Fatalf("nothing printed while the ingest ledgers were read:\n%q", printed)
	}
}

// Every ingest-ledger read shares one section deadline, so the section ends
// within that deadline however many streams the tenant has.
func TestSupportTenantLedgerReadsShareOneSectionDeadline(t *testing.T) {
	src := supportTestSource()
	var mu sync.Mutex
	var deadlines []time.Time
	src.runtimeHook = func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("ingest ledger read without a deadline")
		}
		mu.Lock()
		deadlines = append(deadlines, deadline)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		return nil
	}
	if err := runSupportTenant(t.Context(), &bytes.Buffer{}, src, supportTestJWT, supportTestTenant, supportTestOptions(false)); err != nil {
		t.Fatal(err)
	}
	if len(deadlines) != 2 {
		t.Fatalf("ledger reads=%d, want 2", len(deadlines))
	}
	if !deadlines[0].Equal(deadlines[1]) {
		t.Fatalf("ledger reads got separate deadlines %s and %s; each stream restarted the clock", deadlines[0], deadlines[1])
	}
}

// A Foghorn that never answers costs one section deadline per section, and
// the report still lists every stream and names what was not read.
func TestSupportTenantBoundsUnansweredSections(t *testing.T) {
	src := supportTestSource()
	var streams []*commodorepb.TenantStreamEntry
	for i := range 40 {
		streams = append(streams, &commodorepb.TenantStreamEntry{
			StreamId: fmt.Sprintf("aaaaaaaa-0000-4000-8000-%012d", i+1), InternalName: fmt.Sprintf("live_%02d", i),
			PlaybackId: fmt.Sprintf("pb-%02d", i), IngestMode: "pull", LastClusterId: "media-eu-1",
		})
	}
	src.streamPages = []*commodorepb.AdminListTenantStreamsResponse{{TenantId: supportTestTenant, Streams: streams}}
	src.runtimeHook = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	src.playbackHook = src.runtimeHook
	opts := supportTestOptions(false)
	opts.SectionTimeout = 200 * time.Millisecond
	var out bytes.Buffer
	started := time.Now()
	err := runSupportTenant(t.Context(), &out, src, supportTestJWT, supportTestTenant, opts)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("command took %s with a 200ms section deadline", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "40 of 40 ingest ledgers not read") {
		t.Fatalf("err=%v", err)
	}
	text := out.String()
	if got := strings.Count(text, "state=unknown (ingest ledger unavailable: "); got != 40 {
		t.Fatalf("unknown streams=%d, want 40:\n%s", got, text)
	}
	if !strings.Contains(text, "Viewer failures since") || !strings.Contains(text, "unavailable: context deadline exceeded") {
		t.Fatalf("viewer failure section missing:\n%s", text)
	}
}

func TestSupportTenantWithoutStreamsSkipsPlayback(t *testing.T) {
	src := supportTestSource()
	src.streamPages = nil
	var out bytes.Buffer
	if err := runSupportTenant(t.Context(), &out, src, supportTestJWT, supportTestTenant, supportTestOptions(false)); err != nil {
		t.Fatal(err)
	}
	if len(src.playbackReqs) != 0 {
		t.Fatal("an empty stream list asked Foghorn for every stream's playback answers")
	}
	if !strings.Contains(out.String(), "Streams (0)\n  none\n") {
		t.Fatalf("output:\n%s", out.String())
	}
}
