package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	containTestTenant = "7e570000-0000-4000-8000-000000000009"
	containTestWallet = "0x00000000000000000000000000000000000000AA"
)

// fakeContainment is the three services with the state of one tenant. Every
// change is recorded in changes and takes effect on the next read.
type fakeContainment struct {
	tenant    string
	protected string
	suspended bool
	sessions  int64
	pending   int64
	// Usable object IDs by capability.
	usable  map[string][]string
	blocked []string
	// failures maps "capability/id" to the error of its change.
	failures map[string]error
	readErr  map[string]error
	// onSuspend runs when the tenant is suspended.
	onSuspend func()
	changes   []string
	reasons   map[string]bool
}

func newFakeContainment(tenant string) *fakeContainment {
	return &fakeContainment{tenant: tenant, sessions: 2, usable: map[string][]string{
		containAPITokens: {"token-1", "token-2"}, containSigningKeys: {"key-1"}, containStreams: {"stream-1", "stream-2"},
		containPushTargets: {"push-1"}, containWebhooks: {"hook-1"}, containInvites: {"invite-received", "invite-sent"},
		containEnrollmentTokens: {"enroll-1"}, containNodes: {"node-1"}, containClusters: {"cluster-1"}, containWallets: {containTestWallet},
	}, failures: map[string]error{}, readErr: map[string]error{}, reasons: map[string]bool{}}
}

func (f *fakeContainment) services() containmentServices {
	return containmentServices{commodore: f, quartermaster: f, bosun: f, evictNode: func(_ context.Context, clusterID, nodeID string) error {
		if clusterID != "cluster-1" {
			return errors.New("wrong cluster " + clusterID)
		}
		_, err := f.change(containNodes, nodeID, "evict")
		return err
	}}
}

func (f *fakeContainment) change(capability, id, reason string) (bool, error) {
	f.changes = append(f.changes, capability+"/"+id)
	f.reasons[reason] = true
	if err := f.failures[capability+"/"+id]; err != nil {
		return false, err
	}
	before := len(f.usable[capability])
	f.usable[capability] = slices.DeleteFunc(f.usable[capability], func(have string) bool { return have == id })
	return len(f.usable[capability]) < before, nil
}

func (f *fakeContainment) AdminGetTenantContainment(context.Context, *commodorepb.AdminGetTenantContainmentRequest) (*commodorepb.AdminGetTenantContainmentResponse, error) {
	out := &commodorepb.AdminGetTenantContainmentResponse{TenantId: f.tenant, HasAccount: true, ProtectedReason: f.protected, Suspended: f.suspended, LiveSessions: f.sessions, PendingKeyInvalidations: f.pending}
	for _, id := range f.usable[containSigningKeys] {
		out.ActiveSigningKeys = append(out.ActiveSigningKeys, &commodorepb.TenantSigningKeyEntry{Id: id, Name: "player"})
	}
	return out, f.readErr["account"]
}

// The listings return one object a page, so a run that reads only the first page fails.
func containPage(ids []string, after string) (id string, more bool) {
	for i, candidate := range ids {
		if candidate > after {
			return candidate, i < len(ids)-1
		}
	}
	return "", false
}

func (f *fakeContainment) AdminListTenantEnabledPushTargets(_ context.Context, req *commodorepb.AdminListTenantEnabledPushTargetsRequest) (*commodorepb.AdminListTenantEnabledPushTargetsResponse, error) {
	out := &commodorepb.AdminListTenantEnabledPushTargetsResponse{}
	if id, more := containPage(f.usable[containPushTargets], req.GetAfterId()); id != "" {
		out.HasMore, out.PushTargets = more, []*commodorepb.TenantEndpoint{{Id: id, Scheme: "rtmp", Host: "relay.example"}}
	}
	return out, nil
}

func (f *fakeContainment) AdminListTenantStreams(_ context.Context, req *commodorepb.AdminListTenantStreamsRequest) (*commodorepb.AdminListTenantStreamsResponse, error) {
	out := &commodorepb.AdminListTenantStreamsResponse{}
	all := []string{"stream-0", "stream-1", "stream-2"}
	if id, more := containPage(all, req.GetAfterStreamId()); id != "" {
		out.HasMore, out.Streams = more, []*commodorepb.TenantStreamEntry{{StreamId: id, Title: "show", OperatorBlocked: !slices.Contains(f.usable[containStreams], id)}}
	}
	return out, nil
}

func (f *fakeContainment) AdminListAPITokens(context.Context, string, bool, *commonpb.CursorPaginationRequest) (*commodorepb.AdminListAPITokensResponse, error) {
	out := &commodorepb.AdminListAPITokensResponse{Tokens: []*commodorepb.AdminAPITokenInfo{{Id: "token-0", Status: "inactive"}}}
	for _, id := range f.usable[containAPITokens] {
		out.Tokens = append(out.Tokens, &commodorepb.AdminAPITokenInfo{Id: id, TokenName: "ci", Status: "active"})
	}
	return out, nil
}

func (f *fakeContainment) AdminListTenantUsers(context.Context, *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	return &commodorepb.AdminListTenantUsersResponse{Users: []*commodorepb.TenantUserEntry{{UserId: "user-1", Wallets: []*commodorepb.TenantUserWallet{{ChainType: "ethereum", Address: strings.ToLower(containTestWallet)}}}}}, nil
}

func (f *fakeContainment) AdminListBlocklistEntries(context.Context, *commodorepb.AdminListBlocklistEntriesRequest) (*commodorepb.AdminListBlocklistEntriesResponse, error) {
	out := &commodorepb.AdminListBlocklistEntriesResponse{}
	for _, value := range f.blocked {
		out.Entries = append(out.Entries, &commodorepb.BlocklistEntry{Value: value})
	}
	return out, nil
}

func (f *fakeContainment) AdminSuspendTenant(_ context.Context, req *commodorepb.AdminSuspendTenantRequest) (*commodorepb.AdminTenantSuspensionResponse, error) {
	if _, err := f.change(containSuspension, req.GetTenantId(), req.GetReason()); err != nil {
		return nil, err
	}
	changed := !f.suspended
	f.suspended, f.sessions = true, 0
	if f.onSuspend != nil {
		f.onSuspend()
	}
	return &commodorepb.AdminTenantSuspensionResponse{Suspended: true, Changed: changed}, nil
}

func (f *fakeContainment) AdminRevokeTenantSessions(_ context.Context, req *commodorepb.AdminRevokeTenantSessionsRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	_, err := f.change(containSessions, req.GetTenantId(), req.GetReason())
	f.sessions = 0
	return &commodorepb.AdminTenantContainmentResult{Changed: true}, err
}

func (f *fakeContainment) account(capability string, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	changed, err := f.change(capability, req.GetTargetId(), req.GetReason())
	return &commodorepb.AdminTenantContainmentResult{Changed: changed}, err
}

func (f *fakeContainment) AdminRevokeTenantAPIToken(_ context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return f.account(containAPITokens, req)
}

func (f *fakeContainment) AdminRevokeTenantSigningKey(_ context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return f.account(containSigningKeys, req)
}

func (f *fakeContainment) AdminDisableTenantPushTarget(_ context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	return f.account(containPushTargets, req)
}

func (f *fakeContainment) AdminBlockStream(_ context.Context, req *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	changed, err := f.change(containStreams, req.GetStream(), req.GetReason())
	return &commodorepb.AdminStreamModerationResponse{Blocked: true, Changed: changed}, err
}

func (f *fakeContainment) AdminAddBlocklistEntry(_ context.Context, req *commodorepb.AdminAddBlocklistEntryRequest) (*commodorepb.AdminAddBlocklistEntryResponse, error) {
	if req.GetEntryType() != "wallet_address" || req.GetSourceTenantId() != f.tenant {
		return nil, errors.New("wrong blocklist entry")
	}
	_, err := f.change(containWallets, req.GetValue(), req.GetReason())
	f.blocked = append(f.blocked, req.GetValue())
	return &commodorepb.AdminAddBlocklistEntryResponse{Created: true}, err
}

func (f *fakeContainment) DiagnoseWebhooks(context.Context, string) (*bosunpb.DiagnoseWebhooksResponse, error) {
	if err := f.readErr["webhooks"]; err != nil {
		return nil, err
	}
	out := &bosunpb.DiagnoseWebhooksResponse{Endpoints: []*bosunpb.WebhookEndpointDiagnosis{
		{Endpoint: &bosunpb.WebhookEndpoint{Id: "hook-0", Status: bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_DISABLED}},
	}}
	for _, id := range f.usable[containWebhooks] {
		out.Endpoints = append(out.Endpoints, &bosunpb.WebhookEndpointDiagnosis{PendingDeliveries: 3,
			Endpoint: &bosunpb.WebhookEndpoint{Id: id, Url: "https://hooks.example", Status: bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED}})
	}
	return out, nil
}

func (f *fakeContainment) AdminDisableTenantWebhookEndpoint(_ context.Context, req *bosunpb.AdminDisableTenantWebhookEndpointRequest) (*bosunpb.AdminDisableTenantWebhookEndpointResponse, error) {
	changed, err := f.change(containWebhooks, req.GetEndpointId(), req.GetReason())
	return &bosunpb.AdminDisableTenantWebhookEndpointResponse{Changed: changed, SkippedDeliveries: 3}, err
}

func (f *fakeContainment) AdminGetTenantInfrastructure(context.Context, *quartermasterpb.AdminGetTenantInfrastructureRequest) (*quartermasterpb.AdminGetTenantInfrastructureResponse, error) {
	if err := f.readErr["infrastructure"]; err != nil {
		return nil, err
	}
	out := &quartermasterpb.AdminGetTenantInfrastructureResponse{TenantId: f.tenant, TenantName: "Contained Co",
		Clusters: []*quartermasterpb.TenantOwnedCluster{{ClusterId: "cluster-0"}},
		Nodes:    []*quartermasterpb.TenantOwnedNode{{NodeId: "node-0", ClusterId: "cluster-0", Status: "evicted"}},
		Access:   []*quartermasterpb.TenantClusterAccessEntry{{ClusterId: "shared-1", TenantId: f.tenant, Direction: "held", AccessSource: "platform_tier", IsActive: true, PlatformOwnedCluster: true}}}
	for _, id := range f.usable[containInvites] {
		out.PendingInvites = append(out.PendingInvites, &quartermasterpb.TenantInviteEntry{Id: id, ClusterId: "cluster-1", Direction: "sent"})
	}
	for _, id := range f.usable[containEnrollmentTokens] {
		out.EnrollmentTokens = append(out.EnrollmentTokens, &quartermasterpb.TenantEnrollmentTokenEntry{Id: id, Kind: "edge_node"})
	}
	for _, id := range f.usable[containNodes] {
		out.Nodes = append(out.Nodes, &quartermasterpb.TenantOwnedNode{NodeId: id, ClusterId: "cluster-1", Status: "active"})
	}
	for _, id := range f.usable[containClusters] {
		out.Clusters = append(out.Clusters, &quartermasterpb.TenantOwnedCluster{ClusterId: id, IsActive: true})
	}
	return out, nil
}

func (f *fakeContainment) infrastructure(capability string, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	changed, err := f.change(capability, req.GetTargetId(), req.GetReason())
	return &quartermasterpb.AdminTenantInfrastructureChangeResult{Changed: changed}, err
}

func (f *fakeContainment) AdminRevokeTenantEnrollmentToken(_ context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return f.infrastructure(containEnrollmentTokens, req)
}

func (f *fakeContainment) AdminRevokeTenantClusterInvite(_ context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return f.infrastructure(containInvites, req)
}

func (f *fakeContainment) AdminDeactivateTenantCluster(_ context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return f.infrastructure(containClusters, req)
}

func (f *fakeContainment) AdminAuthorizeTenantNodeEviction(_ context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	f.changes = append(f.changes, "authorize/"+req.GetTargetId())
	return &quartermasterpb.AdminTenantInfrastructureChangeResult{Changed: true}, f.failures["authorize/"+req.GetTargetId()]
}

func runContain(t *testing.T, f *fakeContainment, opts tenantContainOptions) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	opts.TenantID, opts.Reason, opts.ErrOut = f.tenant, "abuse", &errOut
	if opts.In == nil {
		opts.In = strings.NewReader("")
	}
	err := runTenantContain(t.Context(), &out, f.services(), "jwt", opts)
	return out.String(), errOut.String(), err
}

func containReportOf(t *testing.T, body string) *containmentReport {
	t.Helper()
	report := &containmentReport{}
	if err := json.Unmarshal([]byte(body), report); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, body)
	}
	return report
}

func TestContainPreviewListsEverythingAndChangesNothing(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	text, _, err := runContain(t, f, tenantContainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"token-1", "token-2", "key-1", "stream-1", "stream-2", "push-1", "hook-1", "3 queued deliveries", "invite-sent", "invite-received",
		"enroll-1", "node-1", "cluster-1", "2 live sessions", "held cluster=shared-1", "nothing was changed"} {
		if !strings.Contains(text, want) {
			t.Errorf("preview lacks %q:\n%s", want, text)
		}
	}
	for _, contained := range []string{"token-0", "stream-0", "hook-0", "node-0", "cluster-0", containTestWallet} {
		if strings.Contains(text, contained) {
			t.Errorf("preview lists %q, which containment would not touch", contained)
		}
	}
	if len(f.changes) != 0 {
		t.Fatalf("preview made changes: %v", f.changes)
	}

	body, _, err := runContain(t, f, tenantContainOptions{JSON: true, tenantContainmentScope: tenantContainmentScope{Selected: []string{containWebhooks}}})
	if err != nil {
		t.Fatal(err)
	}
	report := containReportOf(t, body)
	if report.Mode != containPreview || len(report.Items) != 1 || report.Items[0].ID != "hook-1" || len(f.changes) != 0 {
		t.Fatalf("selected preview=%+v changes=%v", report, f.changes)
	}
}

func TestContainApplyNeedsScopeReasonAndSession(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	if _, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true}); err == nil || !strings.Contains(err.Error(), "explicit scope") {
		t.Errorf("apply without a scope: %v", err)
	}
	opts := tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{TenantID: containTestTenant, Selected: []string{containStreams}}}
	if err := runTenantContain(t.Context(), &bytes.Buffer{}, f.services(), "jwt", opts); err == nil || !strings.Contains(err.Error(), "--reason") {
		t.Errorf("apply without a reason: %v", err)
	}
	opts.Reason = "abuse"
	if err := runTenantContain(t.Context(), &bytes.Buffer{}, f.services(), "", opts); err == nil || !strings.Contains(err.Error(), "platform-operator session") {
		t.Errorf("apply without a session: %v", err)
	}
	if len(f.changes) != 0 {
		t.Fatalf("a refused run made changes: %v", f.changes)
	}
	if selected := containSelection(true, false, nil); slices.Contains(selected, containWallets) || len(selected) != len(containCapabilities) {
		t.Fatalf("--all selects %v", selected)
	}
}

func TestContainApplyConfirmsTheTenantName(t *testing.T) {
	for typed, accepted := range map[string]bool{"Contained Co\n": true, "contained co\n": false, "y\n": false, "": false} {
		f := newFakeContainment(containTestTenant)
		_, prompt, err := runContain(t, f, tenantContainOptions{Apply: true, tenantContainmentScope: tenantContainmentScope{Selected: []string{containStreams}}, In: strings.NewReader(typed)})
		if (err == nil) != accepted || (len(f.changes) > 0) != accepted {
			t.Errorf("typed %q: err=%v changes=%v", typed, err, f.changes)
		}
		if !strings.Contains(prompt, "Contained Co") {
			t.Errorf("prompt=%q", prompt)
		}
	}
}

func TestContainApplyAllSuspendsFirstAndHandlesWhatAppearedMeanwhile(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	f.onSuspend = func() { f.usable[containAPITokens] = append(f.usable[containAPITokens], "token-late") }
	body, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, JSON: true, tenantContainmentScope: tenantContainmentScope{Selected: containSelection(true, false, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"suspension/" + containTestTenant, "api-tokens/token-1", "api-tokens/token-2", "api-tokens/token-late", "signing-keys/key-1",
		"streams/stream-1", "streams/stream-2", "push-targets/push-1", "webhooks/hook-1", "invites/invite-received", "invites/invite-sent",
		"enrollment-tokens/enroll-1", "authorize/node-1", "nodes/node-1", "clusters/cluster-1"}
	if !slices.Equal(f.changes, want) {
		t.Fatalf("changes:\n%v\nwant\n%v", f.changes, want)
	}
	report := containReportOf(t, body)
	if !report.Complete || len(report.Remaining) != 0 || !report.Suspended || len(report.Access) != 1 || report.Reason != "abuse" || !f.reasons["abuse"] {
		t.Fatalf("report=%+v", report)
	}
	if len(f.blocked) != 0 {
		t.Fatal("--all blocked a wallet")
	}

	f.changes = nil
	if _, _, err = runContain(t, f, tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: containSelection(true, false, nil)}}); err != nil || len(f.changes) != 0 {
		t.Fatalf("rerun of a complete containment: err=%v changes=%v", err, f.changes)
	}
}

func TestContainContinuesAfterAFailureAndARerunFinishes(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	f.failures["api-tokens/token-1"] = status.Error(codes.Unavailable, "database is down")
	f.failures["nodes/node-1"] = errors.New("no controller")
	selected := containSelection(true, false, nil)
	body, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, JSON: true, tenantContainmentScope: tenantContainmentScope{Selected: selected}})
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("a partial run ended with %v", err)
	}
	report := containReportOf(t, body)
	var remaining []string
	for _, item := range report.Remaining {
		remaining = append(remaining, item.ID)
	}
	if report.Complete || !slices.Equal(remaining, []string{"token-1", "node-1"}) || !slices.Contains(f.changes, "clusters/cluster-1") {
		t.Fatalf("remaining=%v changes=%v", remaining, f.changes)
	}

	f.failures, f.changes = map[string]error{}, nil
	if _, _, err = runContain(t, f, tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: selected}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.changes, []string{"api-tokens/token-1", "authorize/node-1", "nodes/node-1"}) {
		t.Fatalf("rerun changes=%v", f.changes)
	}
}

func TestContainRefusesProtectedOrUnverifiableTenants(t *testing.T) {
	all := containSelection(true, true, nil)
	for _, apply := range []bool{true, false} {
		f := newFakeContainment(containTestTenant)
		f.protected = "active_platform_operator"
		if _, _, err := runContain(t, f, tenantContainOptions{Apply: apply, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: all}}); err == nil || !strings.Contains(err.Error(), "active_platform_operator") || len(f.changes) != 0 {
			t.Errorf("protected tenant, apply=%t: err=%v changes=%v", apply, err, f.changes)
		}
	}
	f := newFakeContainment(containTestTenant)
	f.readErr["account"] = errors.New("unreachable")
	if _, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: all}}); err == nil || len(f.changes) != 0 {
		t.Errorf("unknown protection: err=%v changes=%v", err, f.changes)
	}
	f = newFakeContainment(containTestTenant)
	f.failures["suspension/"+containTestTenant] = status.Error(codes.FailedPrecondition, "platform operator")
	if _, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: all}}); err == nil || len(f.changes) != 1 {
		t.Errorf("refused suspension: err=%v changes=%v", err, f.changes)
	}
}

func TestContainIsIncompleteWhileAReadFailsOrAnInvalidationIsPending(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	f.readErr["webhooks"] = errors.New("unreachable")
	if _, _, err := runContain(t, f, tenantContainOptions{tenantContainmentScope: tenantContainmentScope{Selected: []string{containStreams}}}); err == nil {
		t.Error("a preview with a failed read succeeded")
	}
	if text, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: containSelection(true, false, nil)}}); err == nil || !strings.Contains(text, "read webhooks") {
		t.Errorf("a run that could not read the webhooks ended with %v:\n%s", err, text)
	}

	f = newFakeContainment(containTestTenant)
	f.pending = 1
	body, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, JSON: true, tenantContainmentScope: tenantContainmentScope{Selected: []string{containSigningKeys}}})
	report := containReportOf(t, body)
	if err == nil || len(report.Remaining) != 1 || !report.Remaining[0].Waiting || !slices.Equal(f.changes, []string{"signing-keys/key-1"}) {
		t.Fatalf("pending invalidation: err=%v report=%+v changes=%v", err, report, f.changes)
	}
	if len(report.Warnings) != 1 || report.NotSelected[containStreams] != 2 {
		t.Fatalf("warnings=%v not selected=%v", report.Warnings, report.NotSelected)
	}
}

func TestContainBlocksWalletsOnlyOnRequestAndKeepsExistingEntries(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	for range 2 {
		if _, _, err := runContain(t, f, tenantContainOptions{Apply: true, Yes: true, tenantContainmentScope: tenantContainmentScope{Selected: containSelection(false, true, func(string) bool { return false })}}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(f.changes, []string{"wallet-blocks/" + containTestWallet}) {
		t.Fatalf("changes=%v", f.changes)
	}
}

func TestUnsuspendSaysContainmentStays(t *testing.T) {
	var out bytes.Buffer
	if err := writeTenantSuspension(&out, &commodorepb.AdminTenantSuspensionResponse{Changed: true}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), containmentStaysNote) {
		t.Fatalf("unsuspend output: %s", out.String())
	}
}

// A caller other than the command plans and applies without a prompt or output.
func TestContainPlanAndApplyStandAlone(t *testing.T) {
	f := newFakeContainment(containTestTenant)
	scope := tenantContainmentScope{TenantID: containTestTenant, Reason: "abuse", Selected: []string{containStreams}}
	plan, err := planTenantContainment(t.Context(), f.services(), "jwt", scope)
	if err != nil || len(plan.Items) != 2 || len(f.changes) != 0 {
		t.Fatalf("plan=%+v err=%v changes=%v", plan, err, f.changes)
	}
	for _, other := range []tenantContainmentScope{
		{TenantID: inspectTenant, Reason: "abuse", Selected: scope.Selected}, {TenantID: containTestTenant, Reason: "abuse", Selected: []string{containWebhooks}},
		{TenantID: containTestTenant, Reason: "abuse"}, {TenantID: containTestTenant, Selected: scope.Selected},
	} {
		if err = applyTenantContainment(t.Context(), f.services(), "jwt", other, plan); err == nil || len(f.changes) != 0 {
			t.Fatalf("scope %+v applied to another plan: err=%v changes=%v", other, err, f.changes)
		}
	}
	if err = applyTenantContainment(t.Context(), f.services(), "jwt", scope, plan); err != nil || !plan.Complete || len(plan.Results) != 2 {
		t.Fatalf("applied=%+v err=%v", plan, err)
	}
}
