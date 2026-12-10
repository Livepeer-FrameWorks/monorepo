package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

var signalsNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

const (
	sigTenantA   = "5e000000-0000-4000-8000-00000000000a"
	sigTenantB   = "5e000000-0000-4000-8000-00000000000b"
	sigTenantC   = "5e000000-0000-4000-8000-00000000000c"
	sigTenantD   = "5e000000-0000-4000-8000-00000000000d"
	sigTenantE   = "5e000000-0000-4000-8000-00000000000e"
	sigTenantOld = "5e000000-0000-4000-8000-0000000000f0"
)

// signalsCreated is when each new tenant signed up: five inside the 09:00 hour.
var signalsCreated = map[string]time.Time{
	sigTenantA: time.Date(2026, 12, 10, 9, 5, 0, 0, time.UTC),
	sigTenantB: time.Date(2026, 12, 10, 9, 15, 0, 0, time.UTC),
	sigTenantC: time.Date(2026, 12, 10, 9, 20, 0, 0, time.UTC),
	sigTenantD: time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC),
	sigTenantE: time.Date(2026, 12, 10, 9, 40, 0, 0, time.UTC),
}

// fakeSignalsSource answers every read with canned data and records the calls
// and whether each carried the operator JWT.
type fakeSignalsSource struct {
	mu               sync.Mutex
	calls            []string
	recordErr        error
	periscopeErr     error
	extraEndpoint    bool
	dropOldNode      bool
	periscopeRequest *periscopepb.GetPlatformSignalsRequest
	nodesJWT         string
	fingerprintsJWT  string
}

func (f *fakeSignalsSource) call(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

func (f *fakeSignalsSource) RecordSignalsRead(context.Context) error {
	f.call("record")
	return f.recordErr
}

func (f *fakeSignalsSource) ListTenants(_ context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTenantsResponse, error) {
	f.call("tenants")
	if page.GetAfter() == "" {
		next := "p2"
		return &quartermasterpb.ListTenantsResponse{Tenants: []*quartermasterpb.Tenant{
			{Id: sigTenantOld, Name: "old-tenant", IsActive: true, CreatedAt: inspectTS(signalsNow.Add(-30 * 24 * time.Hour))},
			{Id: sigTenantA, Name: "fresh-a", IsActive: true, CreatedAt: inspectTS(signalsCreated[sigTenantA])},
			{Id: sigTenantB, Name: "fresh-b", IsActive: true, CreatedAt: inspectTS(signalsCreated[sigTenantB])},
		}, Pagination: &commonpb.CursorPaginationResponse{HasNextPage: true, EndCursor: &next}}, nil
	}
	return &quartermasterpb.ListTenantsResponse{Tenants: []*quartermasterpb.Tenant{
		{Id: sigTenantE, Name: "fresh-e", IsActive: true, CreatedAt: inspectTS(signalsCreated[sigTenantE])},
		{Id: sigTenantC, Name: "fresh-c", IsActive: true, CreatedAt: inspectTS(signalsCreated[sigTenantC])},
		{Id: sigTenantD, Name: "fresh-d", IsActive: false, CreatedAt: inspectTS(signalsCreated[sigTenantD])},
	}}, nil
}

func (f *fakeSignalsSource) ListTenantUsers(_ context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	f.call("users:" + req.GetTenantId())
	created := inspectTS(signalsCreated[req.GetTenantId()])
	user := &commodorepb.TenantUserEntry{UserId: "u-" + req.GetTenantId(), Email: "owner-" + req.GetTenantId() + "@example.com", Role: "owner", Verified: true, CreatedAt: created}
	if req.GetTenantId() == sigTenantB {
		user.Email, user.Verified = "", false
		user.Wallets = []*commodorepb.TenantUserWallet{{ChainType: "ethereum", Address: "0xWalletSecretAddress", CreatedAt: created}}
	}
	return &commodorepb.AdminListTenantUsersResponse{TenantId: req.GetTenantId(), Users: []*commodorepb.TenantUserEntry{user}}, nil
}

func (f *fakeSignalsSource) PlatformSignals(_ context.Context, req *periscopepb.GetPlatformSignalsRequest) (*periscopepb.GetPlatformSignalsResponse, error) {
	f.call("periscope")
	f.periscopeRequest = req
	if f.periscopeErr != nil {
		return nil, f.periscopeErr
	}
	ingest := func(id string, after time.Duration, addresses ...string) *periscopepb.PlatformSignupActivity {
		return &periscopepb.PlatformSignupActivity{TenantId: id, FirstIngestAt: inspectTS(signalsCreated[id].Add(after)), IngestStarts: 3,
			SourceAddresses: addresses, CountryCodes: []string{"NL"}}
	}
	a := ingest(sigTenantA, 5*time.Minute, "198.51.100.7")
	a.IpBucket = "203.0.113.0/24"
	b := ingest(sigTenantB, 2*time.Hour, "198.51.100.7")
	b.IpBucket = "203.0.113.0/24"
	resp := &periscopepb.GetPlatformSignalsResponse{
		Signups: []*periscopepb.PlatformSignupActivity{a, b, ingest(sigTenantC, time.Hour), ingest(sigTenantD, time.Hour), ingest(sigTenantE, time.Hour)},
		Tenants: []*periscopepb.PlatformTenantSignal{
			{TenantId: sigTenantA, IngestSeconds: 11 * 3600, EgressBytes: 3 << 30, ApiRequests: 10},
			{TenantId: sigTenantB, LivepeerSeconds: 4000, LocalTranscodeSeconds: 20},
			{TenantId: sigTenantOld, ApiRequests: 200, ApiErrors: 150, ApiDurationMs: 40000, ApiComplexity: 9000, DvrFailures: 6, AnomalousIngestSessions: 1,
				ApiNotFound: 120, ApiForbidden: 20, ApiInvalidArgument: 5, ApiUnauthenticated: 2},
			{TenantId: "00000000-0000-0000-0000-000000000002", ApiRequests: 5000, ApiErrors: 10},
		},
		SharedPublishers: []*periscopepb.PlatformSharedPublisher{{SourceAddress: "198.51.100.7", TenantCount: 2, TenantIds: []string{sigTenantA, sigTenantB}, Starts: 6, CountryCodes: []string{"NL"}}},
		AuthFailures: []*periscopepb.PlatformAuthFailureBucket{
			{IpBucket: "192.0.2.0/24", Failures: 25, Accounts: 3, Tenants: 2, Reasons: []string{"invalid_credentials"}, LastAt: inspectTS(signalsNow.Add(-time.Minute))},
			{IpBucket: "198.51.100.0/24", Failures: 2, Accounts: 1, Tenants: 1, Reasons: []string{"email_not_verified"}},
		},
		ApiAuthFailures: []*periscopepb.PlatformAPIAuthFailureBucket{
			{IpPrefix: "192.0.2.0/24", Surface: "/graphql", Reason: "rate_limited", Failures: 900, FirstAt: inspectTS(signalsNow.Add(-time.Hour)), LastAt: inspectTS(signalsNow.Add(-time.Minute))},
			{IpPrefix: "198.51.100.0/24", Surface: "/auth/login", Reason: "invalid_credential", Failures: 3},
		},
		IngestRefusals: []*periscopepb.PlatformIngestRefusalBucket{
			{IpPrefix: "203.0.113.0/24", Protocol: "RTMP", Reason: "invalid_stream_key", Refusals: 40},
			{IpPrefix: "2001:db8:1::/48", Protocol: "SRT", Reason: "duplicate_ingest", Refusals: 3, TenantIds: []string{sigTenantA}},
		},
	}
	return resp, nil
}

func (f *fakeSignalsSource) GetTenantInventory(_ context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error) {
	f.call("inventory:" + req.GetTenantId())
	resp := &commodorepb.AdminGetTenantInventoryResponse{TenantId: req.GetTenantId()}
	if req.GetTenantId() == sigTenantOld {
		resp.Endpoints = []*commodorepb.TenantEndpoint{
			{Kind: "pull_source", Id: "s-1", StreamId: "s-1", Scheme: "rtsp", Host: "192.168.1.20:554", Enabled: true},
			{Kind: "mist_source", Id: "s-2", StreamId: "s-2", Scheme: "ts-exec", Platform: "exec", Enabled: true},
			{Kind: "push_target", Id: "p-1", StreamId: "s-1", Scheme: "rtmp", Host: "a.rtmp.youtube.com", Enabled: true, Platform: "youtube"},
		}
		if f.extraEndpoint {
			resp.Endpoints = append(resp.Endpoints, &commodorepb.TenantEndpoint{Kind: "push_target", Id: "p-2", StreamId: "s-1", Scheme: "srt", Host: "203.0.113.50:9000", Enabled: true})
		}
	}
	return resp, nil
}

func (f *fakeSignalsSource) DiagnoseWebhooks(_ context.Context, tenantID string) (*bosunpb.DiagnoseWebhooksResponse, error) {
	f.call("webhooks:" + tenantID)
	resp := &bosunpb.DiagnoseWebhooksResponse{TenantId: tenantID}
	hook := func(id, url string) *bosunpb.WebhookEndpointDiagnosis {
		return &bosunpb.WebhookEndpointDiagnosis{Endpoint: &bosunpb.WebhookEndpoint{Id: id, Url: url, Status: bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED}}
	}
	switch tenantID {
	case sigTenantOld:
		resp.Endpoints = append(resp.Endpoints, hook("wh-old", "https://user:pw@hooks.example.com/in/secret-path?token=hook-secret"))
	case sigTenantA:
		resp.Endpoints = append(resp.Endpoints, hook("wh-a", "http://abc.trycloudflare.com/collect?key=tunnel-secret"))
	}
	return resp, nil
}

func (f *fakeSignalsSource) ListNodes(ctx context.Context, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	f.call("nodes")
	f.nodesJWT = ctxkeys.GetJWTToken(ctx)
	owner := sigTenantA
	nodes := []*quartermasterpb.InfrastructureNode{
		{NodeId: "edge-new", ClusterId: "media-a", NodeType: "edge", EnrollmentOrigin: "runtime_enrolled", OwnerTenantId: &owner, CreatedAt: inspectTS(signalsNow.Add(-time.Hour))},
	}
	if !f.dropOldNode {
		nodes = append(nodes, &quartermasterpb.InfrastructureNode{NodeId: "edge-old", ClusterId: "media-a", NodeType: "edge", EnrollmentOrigin: "gitops_seed", CreatedAt: inspectTS(signalsNow.Add(-60 * 24 * time.Hour))})
	}
	return &quartermasterpb.ListNodesResponse{Nodes: nodes}, nil
}

func (f *fakeSignalsSource) ListNodeFingerprints(ctx context.Context, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodeFingerprintsResponse, error) {
	f.call("fingerprints")
	f.fingerprintsJWT = ctxkeys.GetJWTToken(ctx)
	old := signalsNow.Add(-60 * 24 * time.Hour)
	recent := signalsNow.Add(-time.Hour)
	return &quartermasterpb.ListNodeFingerprintsResponse{Fingerprints: []*quartermasterpb.NodeFingerprintBinding{
		{FingerprintId: "fp-new", NodeId: "edge-new", TenantId: sigTenantA, ClusterId: "media-a", FingerprintMachineSha256: strings.Repeat("ab", 32), FirstSeen: inspectTS(recent), LastSeen: inspectTS(recent)},
		{FingerprintId: "fp-old", NodeId: "edge-old", TenantId: sigTenantOld, FingerprintMachineSha256: strings.Repeat("cd", 32), MachineDuplicateCount: 2, FirstSeen: inspectTS(old)},
		{FingerprintId: "fp-clone", NodeId: "edge-clone", TenantId: sigTenantOld, FingerprintMachineSha256: strings.Repeat("cd", 32), MachineDuplicateCount: 2, FirstSeen: inspectTS(old)},
	}}, nil
}

func runSignalsJSON(t *testing.T, src *fakeSignalsSource, opts platformSignalsOptions) (*platformSignalsReport, string, error) {
	t.Helper()
	var buf bytes.Buffer
	opts.JSON, opts.Now = true, func() time.Time { return signalsNow }
	if opts.Since == 0 {
		opts.Since = 24 * time.Hour
	}
	err := runPlatformSignals(t.Context(), &buf, src, "jwt", opts)
	report := &platformSignalsReport{}
	if decodeErr := json.Unmarshal(buf.Bytes(), report); decodeErr != nil {
		t.Fatalf("decode %q: %v", buf.String(), decodeErr)
	}
	return report, buf.String(), err
}

func TestPlatformSignalsCollectsEverySectionAfterRecordingAccess(t *testing.T) {
	src := &fakeSignalsSource{}
	r, _, err := runSignalsJSON(t, src, platformSignalsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if src.calls[0] != "record" {
		t.Fatalf("first call = %s, want the access record", src.calls[0])
	}
	if r.Since != "2026-12-09T12:00:00Z" || r.Until != "2026-12-10T12:00:00Z" {
		t.Fatalf("window = %s..%s", r.Since, r.Until)
	}

	s := r.Signups
	if len(s.Tenants) != 5 || s.Tenants[0].TenantID != sigTenantA || s.Tenants[1].SignupMethod != "wallet" || s.Tenants[0].SignupMethod != "email" || !s.Tenants[0].Verified {
		t.Fatalf("signups = %+v", s.Tenants)
	}
	if a := s.Tenants[0]; a.SignupIPBucket != "203.0.113.0/24" || a.FirstIngestAt != "2026-12-10T09:10:00Z" || a.IngestStarts != 3 || a.IngestAddresses[0] != "198.51.100.7" {
		t.Fatalf("signup A = %+v", a)
	}
	if len(s.PerHour) != 1 || s.PerHour[0].Hour != "2026-12-10T09:00:00Z" || s.PerHour[0].Email != 4 || s.PerHour[0].Wallet != 1 {
		t.Fatalf("per hour = %+v", s.PerHour)
	}
	clusters := map[string]int{}
	for _, c := range s.Clusters {
		clusters[c.Kind+" "+c.Value] = len(c.Tenants)
	}
	if clusters["signup_ip_bucket 203.0.113.0/24"] != 2 || clusters["ingest_address 198.51.100.7"] != 2 || clusters["ingest_country NL"] != 5 || len(clusters) != 3 {
		t.Fatalf("clusters = %v", clusters)
	}
	req := src.periscopeRequest
	if len(req.GetSignupTenantIds()) != 5 || req.GetSignupTenantIds()[0] != sigTenantA || !req.GetSince().AsTime().Equal(signalsNow.Add(-24*time.Hour)) || req.GetLimit() != signalsPeriscopeLimit {
		t.Fatalf("periscope request = %v", req)
	}

	if len(r.Tenants) != 4 || r.Tenants[0].Name != "fresh-a" || r.Tenants[2].APIComplexity != 9000 || r.Tenants[3].Name != "" {
		t.Fatalf("tenants = %+v", r.Tenants)
	}
	if len(r.SharedPublishers) != 1 || r.SharedPublishers[0].TenantCount != 2 {
		t.Fatalf("shared publishers = %+v", r.SharedPublishers)
	}
	if len(r.Endpoints) != 5 {
		t.Fatalf("endpoints = %+v", r.Endpoints)
	}
	for i := 1; i < len(r.Endpoints); i++ {
		if r.Endpoints[i-1].TenantID > r.Endpoints[i].TenantID {
			t.Fatalf("endpoints not grouped by tenant: %+v", r.Endpoints)
		}
	}
	hooks := map[string]signalsEndpoint{}
	for _, e := range r.Endpoints {
		if e.Kind == "webhook" {
			hooks[e.TenantID] = e
		}
	}
	if h := hooks[sigTenantOld]; h.Scheme != "https" || h.Host != "hooks.example.com" || !h.Enabled {
		t.Fatalf("webhook = %+v", h)
	}
	for _, tenant := range []string{sigTenantA, sigTenantB, sigTenantC, sigTenantD, sigTenantE, sigTenantOld} {
		if !strings.Contains(strings.Join(src.calls, " "), "inventory:"+tenant) {
			t.Fatalf("inventory of %s not read: %v", tenant, src.calls)
		}
	}
	if len(r.Nodes) != 2 || r.Nodes[0].NodeID != "edge-new" || r.Nodes[0].OwnerTenantID != sigTenantA {
		t.Fatalf("nodes = %+v", r.Nodes)
	}
	if src.nodesJWT != "" || src.fingerprintsJWT != "jwt" {
		t.Fatalf("nodes JWT=%q fingerprints JWT=%q; nodes must be read with the service token, bindings with the operator session", src.nodesJWT, src.fingerprintsJWT)
	}
	if len(r.Fingerprints) != 3 || r.Fingerprints[0].NodeID != "edge-clone" || r.Fingerprints[0].MachineHash != "cdcdcdcdcdcd" {
		t.Fatalf("fingerprints = %+v", r.Fingerprints)
	}
	if len(r.AuthFailures) != 2 || r.AuthFailures[0].Failures != 25 {
		t.Fatalf("auth failures = %+v", r.AuthFailures)
	}
	if len(r.APIAuthFailures) != 2 || r.APIAuthFailures[0].IPPrefix != "192.0.2.0/24" || r.APIAuthFailures[0].Surface != "/graphql" ||
		r.APIAuthFailures[0].Failures != 900 || r.APIAuthFailures[0].FirstAt == "" {
		t.Fatalf("API auth failures = %+v", r.APIAuthFailures)
	}
	if len(r.IngestRefusals) != 2 || r.IngestRefusals[0].Refusals != 40 || r.IngestRefusals[0].Tenants == nil ||
		len(r.IngestRefusals[1].Tenants) != 1 || r.IngestRefusals[1].Tenants[0] != sigTenantA {
		t.Fatalf("ingest refusals = %+v", r.IngestRefusals)
	}
	for _, tenant := range r.Tenants {
		if tenant.TenantID == sigTenantOld && (tenant.APINotFound != 120 || tenant.APIForbidden != 20 || tenant.APIInvalidArgument != 5 || tenant.APIUnauthenticated != 2) {
			t.Fatalf("error classes of %s = %+v", sigTenantOld, tenant)
		}
	}
	if r.Findings != nil || r.Diff != nil {
		t.Fatalf("findings or diff without --check/--diff: %+v %+v", r.Findings, r.Diff)
	}
}

func TestPlatformSignalsRefusesWithoutAccessRecordOrSession(t *testing.T) {
	src := &fakeSignalsSource{recordErr: errors.New("denied")}
	var buf bytes.Buffer
	err := runPlatformSignals(t.Context(), &buf, src, "jwt", platformSignalsOptions{Since: time.Hour, Now: func() time.Time { return signalsNow }})
	if err == nil || len(src.calls) != 1 || buf.Len() != 0 {
		t.Fatalf("err=%v calls=%v output=%q, want a refusal before any read", err, src.calls, buf.String())
	}
	if err := runPlatformSignals(t.Context(), &buf, &fakeSignalsSource{}, "", platformSignalsOptions{Since: time.Hour}); err == nil || !strings.Contains(err.Error(), "platform-operator") {
		t.Fatalf("without a session: %v", err)
	}
}

func TestPlatformSignalsKeepsOtherSectionsWhenPeriscopeFails(t *testing.T) {
	src := &fakeSignalsSource{periscopeErr: errors.New("periscope down")}
	r, _, err := runSignalsJSON(t, src, platformSignalsOptions{Check: true})
	if err == nil || !strings.Contains(err.Error(), "periscope down") {
		t.Fatalf("err = %v, want the Periscope failure", err)
	}
	if len(r.Errors) != 1 || len(r.Signups.Tenants) != 5 || len(r.Endpoints) != 5 || len(r.Nodes) != 2 || len(r.Findings) == 0 {
		t.Fatalf("errors=%v signups=%d endpoints=%d nodes=%d findings=%d", r.Errors, len(r.Signups.Tenants), len(r.Endpoints), len(r.Nodes), len(r.Findings))
	}
	if r.APIAuthFailures == nil || len(r.APIAuthFailures) != 0 || r.IngestRefusals == nil || len(r.IngestRefusals) != 0 {
		t.Fatalf("Periscope sections after a failed read: API auth failures %+v, ingest refusals %+v", r.APIAuthFailures, r.IngestRefusals)
	}
}

func signalsRuleCounts(findings []inspectFinding) map[string]int {
	rules := map[string]int{}
	for _, f := range findings {
		rules[f.Rule]++
	}
	return rules
}

func TestPlatformSignalsCheckAddsFindingsWithoutDroppingData(t *testing.T) {
	plain, _, err := runSignalsJSON(t, &fakeSignalsSource{}, platformSignalsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	checked, _, err := runSignalsJSON(t, &fakeSignalsSource{}, platformSignalsOptions{Check: true})
	if err != nil {
		t.Fatal(err)
	}
	findings := checked.Findings
	plainJSON, _ := json.Marshal(plain)
	checked.Findings = nil
	checkedJSON, _ := json.Marshal(checked)
	if !bytes.Equal(plainJSON, checkedJSON) {
		t.Fatalf("--check changed collected data:\n%s\n%s", plainJSON, checkedJSON)
	}
	want := map[string]int{
		"signup-burst": 1, "signup-shared-address": 2, "signup-shared-country": 1, "quick-ingest": 1, "shared-publisher": 1,
		"private-host": 1, "tunnel-host": 1, "non-network-scheme": 1, "unusual-protocol": 1,
		"heavy-new-tenant": 2, "api-error-ratio": 1, "api-enumeration": 1, "media-failures": 1, "login-failures": 1,
		"api-auth-failures": 1, "ingest-refusals": 1, "node-enrolled": 2, "shared-fingerprint": 2,
	}
	got := signalsRuleCounts(findings)
	for rule, n := range want {
		if got[rule] != n {
			t.Errorf("rule %s fired %d times, want %d", rule, got[rule], n)
		}
	}
	for rule := range got {
		if _, ok := want[rule]; !ok {
			t.Errorf("unexpected rule %s fired: %+v", rule, findings)
		}
	}
	for _, f := range findings {
		if f.Rule == "tunnel-host" && f.Subject != "tenant "+sigTenantA+" webhook wh-a" {
			t.Errorf("endpoint finding does not name its tenant: %+v", f)
		}
		if f.Rule == "quick-ingest" && f.Subject != "tenant "+sigTenantA {
			t.Errorf("quick ingest flagged %s", f.Subject)
		}
		if f.Rule == "api-enumeration" && (f.Subject != "tenant "+sigTenantOld || !strings.Contains(f.Detail, "120 NotFound")) {
			t.Errorf("enumeration finding = %+v", f)
		}
		if f.Rule == "ingest-refusals" && (f.Subject != "address 203.0.113.0/24" || !strings.Contains(f.Detail, "invalid_stream_key")) {
			t.Errorf("refused-publish finding = %+v", f)
		}
	}
}

func TestPlatformSignalsRulesKeepTheirThresholds(t *testing.T) {
	since := signalsNow.Add(-24 * time.Hour)
	r := &platformSignalsReport{
		Signups: signalsSignups{
			PerHour:  []signalsSignupHour{{Hour: "h", Email: signalsBurstSignups - 1}},
			Tenants:  []signalsSignup{{TenantID: "late", CreatedAt: "2026-12-10T09:00:00Z", FirstIngestAt: "2026-12-10T09:10:01Z"}},
			Clusters: []signalsCluster{{Kind: "ingest_country", Value: "NL", Tenants: []string{"a", "b", "c", "d"}}},
		},
		Tenants: []signalsTenant{
			{TenantID: "few", APIRequests: signalsErrorRatioMinRequests - 1, APIErrors: signalsErrorRatioMinRequests - 1},
			{TenantID: "old-heavy", CreatedAt: since.Add(-time.Second).Format(time.RFC3339), IngestSeconds: signalsHeavyIngestSeconds},
			{TenantID: "media", DVRFailures: signalsMediaFailures - 1, AnomalousIngestSessions: signalsMediaFailures - 1},
			// Few NotFound answers at a high ratio, and many at a low one.
			{TenantID: "few-probes", APIRequests: 10, APINotFound: signalsEnumerationMinErrors - 1},
			{TenantID: "busy", APIRequests: 100 * signalsEnumerationMinErrors, APINotFound: signalsEnumerationMinErrors, APIForbidden: signalsEnumerationMinErrors},
		},
		AuthFailures:    []signalsAuthFailure{{IPBucket: "x", Failures: signalsLoginFailures - 1, Accounts: signalsLoginAccounts - 1}},
		APIAuthFailures: []signalsAPIAuthFailure{{IPPrefix: "y", Failures: signalsAPIAuthFailures - 1}},
		IngestRefusals: []signalsIngestRefusal{
			{IPPrefix: "z", Reason: "invalid_stream_key", Refusals: signalsKeyGuessRefusals - 1},
			{IPPrefix: "z", Reason: "duplicate_ingest", Refusals: signalsIngestRefusals - 1},
		},
		Nodes:        []signalsNode{{NodeID: "n", CreatedAt: since.Add(-time.Second).Format(time.RFC3339)}},
		Fingerprints: []signalsFingerprint{{NodeID: "n", MachineDuplicates: 1, MacsDuplicates: 1, FirstSeen: since.Add(-time.Second).Format(time.RFC3339)}},
	}
	if findings := evaluateSignalsRules(r, since); len(findings) != 0 {
		t.Fatalf("values below every threshold fired: %+v", findings)
	}
}

// Nothing a tenant configured as a secret, and no email or wallet address,
// reaches either output.
func TestPlatformSignalsLeaksNoSecrets(t *testing.T) {
	_, raw, err := runSignalsJSON(t, &fakeSignalsSource{}, platformSignalsOptions{Check: true})
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := runPlatformSignals(t.Context(), &text, &fakeSignalsSource{}, "jwt", platformSignalsOptions{Since: 24 * time.Hour, Check: true, Now: func() time.Time { return signalsNow }}); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"json": raw, "text": text.String()} {
		for _, secret := range []string{"secret", "token=", "?key", "user:pw", "pw@", "/in/", "/collect", "@example.com", "0xWallet", strings.Repeat("ab", 32), strings.Repeat("cd", 32)} {
			if strings.Contains(out, secret) {
				t.Errorf("%s output leaked %q", name, secret)
			}
		}
	}
}

func TestPlatformSignalsSnapshotDiffListsNewAndGoneEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signals.json")
	if _, _, err := runSignalsJSON(t, &fakeSignalsSource{}, platformSignalsOptions{WritePath: path}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := readSignalsSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Findings != nil || len(snapshot.Endpoints) != 5 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	r, _, err := runSignalsJSON(t, &fakeSignalsSource{extraEndpoint: true, dropOldNode: true}, platformSignalsOptions{DiffPath: path})
	if err != nil {
		t.Fatal(err)
	}
	d := r.Diff
	if d == nil || d.PreviousCollectedAt != snapshot.CollectedAt {
		t.Fatalf("diff = %+v", d)
	}
	if len(d.NewEndpoints) != 1 || !strings.Contains(d.NewEndpoints[0], "push_target p-2 srt://203.0.113.50:9000") || len(d.GoneEndpoints) != 0 {
		t.Fatalf("endpoint diff = %+v / %+v", d.NewEndpoints, d.GoneEndpoints)
	}
	if len(d.GoneNodes) != 1 || !strings.HasPrefix(d.GoneNodes[0], "node edge-old ") || len(d.NewNodes) != 0 || len(d.NewFingerprints) != 0 {
		t.Fatalf("node diff = %+v", d)
	}

	stale := filepath.Join(t.TempDir(), "stale.json")
	if err := writeSignalsSnapshot(stale, platformSignalsReport{Version: signalsVersion + 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSignalsJSONRaw(t, stale); err == nil || !strings.Contains(err.Error(), "format version") {
		t.Fatalf("stale snapshot: %v", err)
	}
}

// runSignalsJSONRaw runs with --diff and returns the error without decoding,
// for runs that stop before printing.
func runSignalsJSONRaw(t *testing.T, diffPath string) (string, *fakeSignalsSource, error) {
	t.Helper()
	var buf bytes.Buffer
	src := &fakeSignalsSource{}
	err := runPlatformSignals(t.Context(), &buf, src, "jwt", platformSignalsOptions{Since: time.Hour, DiffPath: diffPath, Now: func() time.Time { return signalsNow }})
	if len(src.calls) != 0 {
		t.Fatalf("a run with an unreadable snapshot read the platform: %v", src.calls)
	}
	return buf.String(), src, err
}

func TestPlatformSignalsTextNamesEverySection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signals.json")
	if _, _, err := runSignalsJSON(t, &fakeSignalsSource{}, platformSignalsOptions{WritePath: path}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := runPlatformSignals(t.Context(), &buf, &fakeSignalsSource{extraEndpoint: true}, "jwt", platformSignalsOptions{Since: 24 * time.Hour, Top: 2, Check: true, DiffPath: path,
		Now: func() time.Time { return signalsNow }}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Platform signals", "window 2026-12-09T12:00:00Z to 2026-12-10T12:00:00Z",
		"Signups in window (5)", "2026-12-10T09:00:00Z total=5 email=4 wallet=1 unknown=0",
		sigTenantA + " (fresh-a) created=2026-12-10T09:05:00Z signup=email", "signup_address=203.0.113.0/24", "first_ingest=2026-12-10T09:10:00Z",
		"ingest_country NL tenants=5",
		"Top by ingest hours", sigTenantA + " (fresh-a) 11.00 h", "Top by Livepeer transcoding", "66.7 media min",
		"Top by API complexity", "9000 total, 45.0 per request", "Top by API duration", "200 ms per request",
		"Top by API error ratio (100+ requests)", "75% of 200", "Top by failed DVR recordings",
		"198.51.100.7 tenants=2 starts=6 countries=NL",
		"Tenant endpoints, scheme and host only (6;", "mist_source ts-exec x1", "webhook https x1",
		"Nodes created in window (1 of 2)", "edge-new cluster=media-a type=edge origin=runtime_enrolled",
		"Fingerprint bindings first seen in window or shared (3 of 3)", "machine=cdcdcdcdcdcd(x2)",
		"192.0.2.0/24 failures=25 accounts=3 tenants=2 reasons=invalid_credentials",
		"Top by API NotFound and Forbidden errors", "not_found=120 forbidden=20 invalid_argument=5 unauthenticated=2 over 200 requests",
		"API calls Bridge rejected by address prefix, route and reason (2)", "192.0.2.0/24 route=/graphql reason=rate_limited failures=900",
		"Publishes Foghorn refused by address prefix, protocol and reason (2)", "203.0.113.0/24 protocol=RTMP reason=invalid_stream_key refusals=40 tenants=-",
		"2001:db8:1::/48 protocol=SRT reason=duplicate_ingest refusals=3 tenants=" + sigTenantA,
		"Changes since", "new endpoints: 1", "push_target p-2 srt://203.0.113.50:9000",
		"[signup-burst] hour 2026-12-10T09:00:00Z", "[tunnel-host] tenant " + sigTenantA + " webhook wh-a", "[node-enrolled] node edge-new",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text output lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "Top by ingest hours") != 1 || strings.Contains(out, "Top by egress\n    "+sigTenantB) {
		t.Errorf("top lists are wrong:\n%s", out)
	}
}

func TestAdminSignalsCommandIsRegistered(t *testing.T) {
	cmd, _, err := newAdminCmd().Find([]string{"signals"})
	if err != nil || cmd.Use != "signals" {
		t.Fatalf("admin signals: %v", err)
	}
	for _, flag := range []string{"since", "top", "check", "write", "diff"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("admin signals lacks --%s", flag)
		}
	}
}
