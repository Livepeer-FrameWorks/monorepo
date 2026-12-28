//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// erasureTenants answers Quartermaster's lookup of the account's name.
type erasureTenants struct{ name string }

func (q erasureTenants) GetTenant(_ context.Context, id string) (*quartermasterpb.GetTenantResponse, error) {
	return &quartermasterpb.GetTenantResponse{Tenant: &quartermasterpb.Tenant{Id: id, Name: q.name}}, nil
}
func (erasureTenants) GetTenantEntitlement(context.Context, string) (*quartermasterpb.GetTenantEntitlementResponse, error) {
	return nil, errors.New("not used")
}
func (erasureTenants) ListActiveTenants(context.Context) ([]string, error) {
	return nil, errors.New("not used")
}

// scriptedEraser answers its calls in order and repeats the last answer. The
// recount calls all of them at the same time.
type scriptedEraser struct {
	mu       *sync.Mutex
	name     string
	calls    *[]string
	blockers []*erasurepb.ErasureBlocker
	answers  []any // *erasurepb.EraseTenantDataResponse or error
	resumed  []string
}

func (e *scriptedEraser) Blockers(context.Context, string) ([]*erasurepb.ErasureBlocker, error) {
	return e.blockers, nil
}

func (e *scriptedEraser) EraseTenantData(_ context.Context, requestID, tenantID, resumeAt string) (*erasurepb.EraseTenantDataResponse, error) {
	if _, err := uuid.Parse(requestID); err != nil || tenantID == "" {
		return nil, errors.New("the call names no request or tenant")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	*e.calls = append(*e.calls, e.name)
	e.resumed = append(e.resumed, resumeAt)
	if len(e.answers) == 0 {
		return erasedAll(0), nil
	}
	answer := e.answers[0]
	if len(e.answers) > 1 {
		e.answers = e.answers[1:]
	}
	if err, failed := answer.(error); failed {
		return nil, err
	}
	return answer.(*erasurepb.EraseTenantDataResponse), nil
}

func erasedAll(deleted int64) *erasurepb.EraseTenantDataResponse {
	none := int64(0)
	return &erasurepb.EraseTenantDataResponse{Done: true, RowsDeleted: deleted, RowsRemaining: &none}
}

// scriptedMedia answers the media step until left is empty.
type scriptedMedia struct {
	mu    *sync.Mutex
	calls *[]string
	left  []MediaRemaining
	lost  []MediaRemaining
	err   error
}

func (m *scriptedMedia) EraseTenantMedia(_ context.Context, tenantID, operatorID string) (MediaErasure, error) {
	if tenantID == "" || operatorID != "operator-1" {
		return MediaErasure{}, errors.New("the call names no tenant or not the operator who asked")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	*m.calls = append(*m.calls, erasureStepMedia)
	return MediaErasure{Remaining: m.left, Unconfirmed: m.lost}, m.err
}

type erasureFixture struct {
	t        *testing.T
	db       *sql.DB
	server   *CommodoreServer
	tenant   string
	mu       sync.Mutex
	calls    []string
	services map[string]*scriptedEraser
	media    *scriptedMedia
	cards    scriptedCards
}

// scriptedCards answers what Purser knows about the account's cards.
type scriptedCards struct {
	values []string
	err    error
}

func (c *scriptedCards) AdminListTenantCardFingerprints(context.Context, *purserpb.AdminListTenantCardFingerprintsRequest) (*purserpb.AdminListTenantCardFingerprintsResponse, error) {
	return &purserpb.AdminListTenantCardFingerprintsResponse{CardFingerprints: c.values}, c.err
}

const erasureTenantName = "Example Studio"

// newErasureFixture has a closed account, and a service behind every step that
// Commodore does not carry out itself.
func newErasureFixture(t *testing.T) *erasureFixture {
	f := &erasureFixture{t: t, db: openErasureDatabase(t), tenant: uuid.NewString(), services: map[string]*scriptedEraser{}}
	f.server = &CommodoreServer{db: f.db, logger: logrus.New(), authorityTenantSource: erasureTenants{erasureTenantName}, erasers: map[string]TenantEraser{}, outsideErasers: map[string]TenantOutsideEraser{}, addressSources: map[string]TenantAddressSource{}}
	for _, service := range tenantAddressServices {
		f.server.addressSources[service] = &fakeAddresses{}
	}
	f.server.cardFingerprints = &f.cards
	f.media = &scriptedMedia{mu: &f.mu, calls: &f.calls}
	f.server.mediaEraser = f.media
	f.server.controlRecipientLookup = func(_ context.Context, request *quartermasterpb.GetTenantControlRecipientsRequest) (*quartermasterpb.GetTenantControlRecipientsResponse, error) {
		answer := &quartermasterpb.GetTenantControlRecipientsResponse{Complete: true}
		for _, cell := range request.GetHistoricalClusterIds() {
			answer.Recipients = append(answer.Recipients, &quartermasterpb.TenantControlRecipient{CellId: cell, SourceClusterIds: []string{cell}})
		}
		return answer, nil
	}
	steps, err := tenantErasureSteps()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if name := step.name; name != erasureStepCommodore && name != erasureStepRecount && name != erasureStepMedia {
			f.services[name] = &scriptedEraser{mu: &f.mu, name: name, calls: &f.calls}
			f.server.erasers[name] = f.services[name]
		}
	}
	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'owner@erasure.test',false,true)`, f.tenant)
	f.exec(`INSERT INTO commodore.tenant_account_states(tenant_id) VALUES($1) ON CONFLICT DO NOTHING`, f.tenant)
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW(),closed_by='op',reason='asked',quartermaster_closed_at=NOW() WHERE tenant_id=$1`, f.tenant)
	return f
}

func (f *erasureFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *erasureFixture) count(query string, args ...any) (n int) {
	f.t.Helper()
	if err := f.db.QueryRowContext(f.t.Context(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func erasureOperator(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "operator-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, uuid.NewString())
	return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, true)
}

func (f *erasureFixture) request(change func(*commodorepb.AdminEraseTenantRequest)) (*commodorepb.AccountErasure, error) {
	req := &commodorepb.AdminEraseTenantRequest{TenantId: f.tenant, TenantName: erasureTenantName, Reference: "T-1", VerificationMethod: "reply from the owner's mailbox"}
	if change != nil {
		change(req)
	}
	return f.server.AdminEraseTenant(erasureOperator(f.t.Context()), req)
}

func (f *erasureFixture) mustRequest() {
	f.t.Helper()
	if _, err := f.request(nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *erasureFixture) state() *commodorepb.AccountErasure {
	f.t.Helper()
	state, err := f.server.tenantAccountState(f.t.Context(), f.tenant)
	if err != nil {
		f.t.Fatal(err)
	}
	return state.GetErasure()
}

func (f *erasureFixture) service(name string) *commodorepb.AccountErasureService {
	f.t.Helper()
	for _, service := range f.state().GetServices() {
		if service.GetService() == name {
			return service
		}
	}
	f.t.Fatalf("the request has no service %q", name)
	return nil
}

// due lets every wait and backoff pass.
func (f *erasureFixture) due() {
	f.exec(`UPDATE commodore.account_erasure_services SET retry_after=NOW()-INTERVAL '1 second' WHERE retry_after IS NOT NULL`)
}

// run carries out what is due, lets the time pass in which every consumer learns
// to drop events of the account, and carries out the rest.
func (f *erasureFixture) run() {
	f.t.Helper()
	f.server.continueTenantErasuresOnce(f.t.Context())
	f.exec(`UPDATE commodore.account_erasures SET fenced_at=NOW()-INTERVAL '1 hour' WHERE fenced_at IS NOT NULL`)
	f.server.continueTenantErasuresOnce(f.t.Context())
}

func TestTenantErasureRequestRefusals_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	refused := func(name string, want codes.Code, change func(*commodorepb.AdminEraseTenantRequest)) {
		t.Helper()
		if _, err := f.request(change); status.Code(err) != want {
			t.Errorf("%s: %v, want %s", name, err, want)
		}
	}
	refused("another name", codes.FailedPrecondition, func(r *commodorepb.AdminEraseTenantRequest) { r.TenantName = "Example" })
	refused("no name", codes.InvalidArgument, func(r *commodorepb.AdminEraseTenantRequest) { r.TenantName = "" })
	refused("no reference", codes.InvalidArgument, func(r *commodorepb.AdminEraseTenantRequest) { r.Reference = " " })
	refused("an address as reference", codes.InvalidArgument, func(r *commodorepb.AdminEraseTenantRequest) { r.Reference = "owner@erasure.test" })
	refused("an address as verification", codes.InvalidArgument, func(r *commodorepb.AdminEraseTenantRequest) { r.VerificationMethod = "mail from owner@erasure.test" })
	refused("no verification", codes.InvalidArgument, func(r *commodorepb.AdminEraseTenantRequest) { r.VerificationMethod = "" })
	refused("no UUID", codes.InvalidArgument, func(r *commodorepb.AdminEraseTenantRequest) { r.TenantId = "all" })
	customer := context.WithValue(erasureOperator(t.Context()), ctxkeys.KeyPlatformOperator, false)
	if _, err := f.server.AdminEraseTenant(customer, &commodorepb.AdminEraseTenantRequest{TenantId: f.tenant}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("customer: %v, want PermissionDenied", err)
	}
	f.services["purser"].blockers = []*erasurepb.ErasureBlocker{{Code: erasureserver.BlockerPrepaidBalance, Detail: "prepaid balance is not zero"}}
	refused("a blocker in Purser", codes.FailedPrecondition, nil)
	f.services["purser"].blockers = nil
	delete(f.server.erasers, "quartermaster")
	refused("Quartermaster cannot be asked", codes.Unavailable, nil)
	f.server.erasers["quartermaster"] = f.services["quartermaster"]
	f.exec(`UPDATE commodore.tenant_account_states SET quartermaster_closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	refused("Quartermaster has not confirmed the closure", codes.FailedPrecondition, nil)
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	refused("an open account", codes.FailedPrecondition, nil)
	if n := f.count(`SELECT count(*) FROM commodore.account_erasures`); n != 0 {
		t.Fatalf("a refused request left %d rows", n)
	}
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW(),closed_by='op',reason='asked',quartermaster_closed_at=NOW() WHERE tenant_id=$1`, f.tenant)

	first, err := f.request(nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.GetState() != "requested" || first.GetRequestedBy() != "operator-1" || first.GetId() == "" || len(first.GetServices()) < 14 {
		t.Fatalf("request = %v", first)
	}
	again, err := f.request(nil)
	if err != nil || again.GetId() != first.GetId() {
		t.Fatalf("a repeated request = %v, %v; want the first one", again, err)
	}
	refused("a second request with another reference", codes.AlreadyExists, func(r *commodorepb.AdminEraseTenantRequest) { r.Reference = "T-2" })
	if n := f.count(`SELECT count(*) FROM commodore.operator_account_audit WHERE tenant_id=$1 AND action='erasure_requested' AND actor_user_id='operator-1'`, f.tenant); n != 1 {
		t.Fatalf("audit entries = %d, want 1", n)
	}
}

func TestTenantErasureRunsInOrderAndCompletes_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	other := uuid.NewString()
	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'other@erasure.test',true,true)`, other)
	f.services["bosun"].answers = []any{&erasurepb.EraseTenantDataResponse{RowsDeleted: 500}, erasedAll(3), erasedAll(0)}
	f.mustRequest()
	f.run()

	got := f.state()
	if got.GetState() != "completed" || got.GetCompletedAt() == nil {
		t.Fatalf("erasure = %v", got)
	}
	at := func(name string) int { return slices.Index(f.calls, name) }
	for _, earlier := range []string{"media", "bosun", "lookout", "skipper", "navigator", "network-observer", "periscope-query", "chatwoot", "listmonk", "stripe", "mollie"} {
		if at(earlier) < 0 || at(earlier) > at("purser") {
			t.Errorf("%s was not erased before purser: %v", earlier, f.calls)
		}
	}
	if at("backups") < at("quartermaster") {
		t.Errorf("backups were asked before quartermaster: %v", f.calls)
	}
	if at("purser") > at("quartermaster") {
		t.Errorf("quartermaster was erased before purser: %v", f.calls)
	}
	if bosun := f.service("bosun"); bosun.GetRowsDeleted() != 503 || bosun.GetRowsRemaining() != 0 || bosun.RowsRemaining == nil {
		t.Errorf("bosun = %v, want both calls added up", bosun)
	}
	// Each service answers once more for the recount.
	if n := len(f.calls) - 1 - slices.Index(f.calls, "quartermaster"); n < 9 {
		t.Errorf("only %d calls after the last erasure: %v", n, f.calls)
	}
	if n := f.count(`SELECT count(*) FROM commodore.users WHERE tenant_id=$1`, f.tenant); n != 0 {
		t.Errorf("%d users are left", n)
	}
	if n := f.count(`SELECT count(*) FROM commodore.users WHERE tenant_id=$1`, other); n != 1 {
		t.Errorf("the other account has %d users, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM commodore.tenant_account_states WHERE tenant_id=$1 AND closed_at IS NOT NULL`, f.tenant); n != 1 {
		t.Error("the closed state of the account is gone")
	}
	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'owner@erasure.test',true,false)`, uuid.NewString())
	f.calls = nil
	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	if len(f.calls) != 0 {
		t.Errorf("a completed erasure was continued: %v", f.calls)
	}
}

// Without the parts that do not exist yet the request stays open, says so, and
// keeps the billing data, the tenant and the users that those parts need.
func TestTenantErasureWaitsForWhatCannotBeErased_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	for _, name := range []string{"chatwoot", "listmonk", "stripe", "mollie", "backups", "skipper"} {
		delete(f.server.erasers, name)
	}
	f.media.left = []MediaRemaining{{Cell: "cell-a", Kind: "upload", Count: 1, Detail: "uploads can still arrive"}}
	f.mustRequest()
	for range 3 {
		f.server.continueTenantErasuresOnce(t.Context())
		f.due()
	}
	if got := f.state(); got.GetState() != "erasing" {
		t.Fatalf("state = %s, want erasing", got.GetState())
	}
	for _, name := range []string{"media", "chatwoot", "stripe", "skipper"} {
		if got := f.service(name); got.GetState() != "waiting" || got.GetWaitingFor() == "" || got.GetFailures() != 0 || got.RowsRemaining != nil {
			t.Errorf("%s = %v, want it waiting with its reason", name, got)
		}
	}
	if got := f.service("bosun"); got.GetState() != "completed" {
		t.Errorf("bosun = %v; an independent service must not wait", got)
	}
	for _, name := range []string{"purser", "quartermaster"} {
		if slices.Contains(f.calls, name) {
			t.Errorf("%s was erased before the parts that need it", name)
		}
	}
	if n := f.count(`SELECT count(*) FROM commodore.users WHERE tenant_id=$1`, f.tenant); n != 1 {
		t.Error("the users were erased before the media")
	}
}

// Media take longer than the wait between two calls. That is no failure; the
// status names every cell and edge that holds something, and afterwards what
// nobody can confirm any more.
func TestTenantErasureShowsWhatMediaRemain_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.media.left = []MediaRemaining{
		{Kind: "stream", Count: 2, Detail: "streams whose deletion has not finished"},
		{Cell: "cell-b", Kind: "edge_copy", Name: "edge-7", Count: 3, Detail: "not reached: not connected"},
	}
	f.mustRequest()
	for range 3 {
		f.server.continueTenantErasuresOnce(t.Context())
		if delay := f.count(`SELECT extract(epoch FROM retry_after-NOW())::int FROM commodore.account_erasure_services WHERE service='media'`); delay < 280 || delay > 300 {
			t.Fatalf("the next call waits %d seconds, want five minutes every time", delay)
		}
		f.due()
	}
	media := f.service("media")
	if media.GetState() != "waiting" || media.GetFailures() != 0 || media.GetLastError() != "" {
		t.Fatalf("media = %v, want it waiting without a failure", media)
	}
	for _, want := range []string{"cell-b", "edge-7", "3", "not reached: not connected", "streams whose deletion has not finished"} {
		if !strings.Contains(media.GetWaitingFor(), want) {
			t.Errorf("waiting for %q, want it to name %q", media.GetWaitingFor(), want)
		}
	}
	if slices.Contains(f.calls, "purser") {
		t.Fatal("billing was erased before the media")
	}

	f.media.left = nil
	f.media.lost = []MediaRemaining{{Cell: "cell-b", Kind: "edge_copy", Name: "edge-7", Count: 3, Detail: "the node was evicted or retired"}}
	f.run()
	media = f.service("media")
	if f.state().GetState() != "completed" || media.GetState() != "completed" || media.GetWaitingFor() != "" {
		t.Fatalf("erasure = %v", f.state())
	}
	if !strings.Contains(media.GetUnconfirmed(), "cell-b") || !strings.Contains(media.GetUnconfirmed(), "edge-7") {
		t.Errorf("unconfirmed = %q, want the edge of the cell", media.GetUnconfirmed())
	}
}

// The cells are read once, before the erasure deletes the rows that name them.
func TestTenantErasureKeepsTheCellsItStartedWith_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.exec(`INSERT INTO commodore.vod_assets(tenant_id,user_id,vod_hash,internal_name,playback_id,filename,origin_cluster_id,storage_cluster_id,thumbnail_serving_cluster_id)
		SELECT tenant_id,id,'v1','v1','v1','v.mp4','cell-made','cell-stored','cell-thumbs' FROM commodore.users WHERE tenant_id=$1`, f.tenant)
	lookup := f.server.controlRecipientLookup
	f.server.controlRecipientLookup = func(context.Context, *quartermasterpb.GetTenantControlRecipientsRequest) (*quartermasterpb.GetTenantControlRecipientsResponse, error) {
		return &quartermasterpb.GetTenantControlRecipientsResponse{UnresolvedClusterIds: []string{"cell-thumbs"}}, nil
	}
	if _, err := f.request(nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want a refusal while a cell is unknown", err)
	}
	f.server.controlRecipientLookup = lookup
	f.mustRequest()
	if n := f.count(`SELECT count(*) FROM commodore.account_erasures WHERE tenant_id=$1 AND media_cells=ARRAY['cell-made','cell-stored','cell-thumbs']`, f.tenant); n != 1 {
		t.Error("the request does not hold the cells that made, stored and serve the video")
	}
}

func TestTenantErasureRecordsFailuresAndBacksOff_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	stuck := int64(2)
	f.services["lookout"].answers = []any{errors.New("connection refused"), errors.New("connection refused"), erasedAll(1)}
	f.services["bosun"].answers = []any{
		&erasurepb.EraseTenantDataResponse{RowsRemaining: &stuck, Remaining: []*erasurepb.TenantDataCount{{Table: "bosun.webhook_endpoints", Rows: 2, DeletedRows: 2}}},
	}
	f.services["purser"].answers = []any{&erasurepb.EraseTenantDataResponse{WaitingFor: []*erasurepb.ErasureBlocker{{Code: "open_billing", Detail: "a late refund"}}}}
	f.mustRequest()
	f.server.continueTenantErasuresOnce(t.Context())
	lookout := f.service("lookout")
	if lookout.GetFailures() != 1 || !strings.Contains(lookout.GetLastError(), "connection refused") || lookout.GetState() != "pending" {
		t.Fatalf("lookout = %v", lookout)
	}
	if bosun := f.service("bosun"); bosun.GetFailures() != 1 || bosun.GetRowsRemaining() != 2 || !strings.Contains(bosun.GetLastError(), "bosun.webhook_endpoints") {
		t.Fatalf("bosun = %v, want the table that keeps rows", bosun)
	}
	before := len(f.calls)
	f.server.continueTenantErasuresOnce(t.Context())
	if len(f.calls) != before {
		t.Fatalf("a failed service was called again before its retry: %v", f.calls[before:])
	}
	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	if delay := f.count(`SELECT extract(epoch FROM retry_after-NOW())::int FROM commodore.account_erasure_services WHERE service='lookout'`); delay < 100 || delay > 125 {
		t.Errorf("the second retry waits %d seconds, want two minutes", delay)
	}
	f.services["bosun"].answers = []any{erasedAll(2)}
	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	if lookout = f.service("lookout"); lookout.GetState() != "completed" || lookout.GetFailures() != 0 || lookout.GetLastError() != "" {
		t.Fatalf("lookout after it recovered = %v", lookout)
	}
	if purser := f.service("purser"); purser.GetState() != "waiting" || !strings.Contains(purser.GetWaitingFor(), "a late refund") {
		t.Fatalf("purser = %v", purser)
	}
	if slices.Contains(f.calls, "quartermaster") {
		t.Fatal("the tenant was erased while billing is open")
	}
}

// A worker that lost its claim must not overwrite the result of the next one,
// and a claim that was never answered is taken over after its lease.
func TestTenantErasureClaimsAreFenced_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.mustRequest()
	claim := func() (string, sql.NullTime) {
		t.Helper()
		claimed, err := f.server.claimTenantErasure(t.Context(), true)
		if err != nil || claimed == nil {
			t.Fatalf("claim = %v, %v", claimed, err)
		}
		return claimed.Service, claimed.AttemptedAt
	}
	first, attempted := claim()
	if second, _ := claim(); second == first {
		t.Fatalf("two workers claimed %s", first)
	}
	f.exec(`UPDATE commodore.account_erasure_services SET retry_after=NOW()+INTERVAL '1 hour' WHERE service<>$1`, first)
	f.exec(`UPDATE commodore.account_erasure_services SET retry_after=NOW()-INTERVAL '1 second' WHERE service=$1`, first)
	if again, _ := claim(); again != first {
		t.Fatalf("claimed %s, want the abandoned %s", again, first)
	}
	if err := f.server.recordTenantErasure(t.Context(), tenantErasureClaim{ClaimAccountErasureServiceRow: commodoredb.ClaimAccountErasureServiceRow{TenantID: f.tenant, Service: first, AttemptedAt: attempted}}, erasedAll(9), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.service(first); got.GetState() == "completed" || got.GetRowsDeleted() != 0 {
		t.Fatalf("a lost claim recorded %v", got)
	}
}

// Rows that came back after a service finished reopen it, and only it.
func TestTenantErasureRecountReopensAService_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.services["periscope-query"].answers = []any{erasedAll(10), erasedAll(4), erasedAll(0)}
	f.mustRequest()
	f.run()
	for range 3 {
		if f.state().GetState() == "completed" {
			break
		}
		f.due()
		f.server.continueTenantErasuresOnce(t.Context())
	}
	if got := f.service("periscope-query"); got.GetRowsDeleted() != 14 {
		t.Errorf("periscope-query = %v, want the rows of the recount added", got)
	}
	if got := f.state(); got.GetState() != "completed" {
		t.Errorf("state = %s, want completed after a clean recount", got.GetState())
	}
	calls := 0
	for _, name := range f.calls {
		if name == "periscope-query" {
			calls++
		}
	}
	if calls < 4 {
		t.Errorf("periscope-query was asked %d times; a service whose recount found rows needs another clean recount", calls)
	}
}

func TestTenantErasureReportsAStalledRequest_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	gauge := func(name string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, nil)
	}
	metrics := &ServerMetrics{TenantErasuresOpen: gauge("open"), TenantErasuresStalled: gauge("stalled"), TenantErasureReadFailures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "failures"}, nil)}
	f.server.metrics = metrics
	f.media.left = []MediaRemaining{{Cell: "cell-a", Kind: "edge_copy", Name: "edge-7", Count: 1}}
	f.mustRequest()
	f.server.continueTenantErasuresOnce(t.Context())
	if open, stalled := testutil.ToFloat64(metrics.TenantErasuresOpen.WithLabelValues()), testutil.ToFloat64(metrics.TenantErasuresStalled.WithLabelValues()); open != 1 || stalled != 0 {
		t.Fatalf("open = %v, stalled = %v; want 1 and 0", open, stalled)
	}
	f.exec(`UPDATE commodore.account_erasures SET progressed_at=NOW()-INTERVAL '8 days'`)
	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	if stalled := testutil.ToFloat64(metrics.TenantErasuresStalled.WithLabelValues()); stalled != 1 {
		t.Fatalf("stalled = %v, want 1: waiting is no progress", stalled)
	}
	if n := testutil.ToFloat64(metrics.TenantErasureReadFailures.WithLabelValues()); n != 0 {
		t.Fatalf("read failures = %v", n)
	}
	if got := f.state().GetProgressedAt().AsTime(); time.Since(got) < 7*24*time.Hour {
		t.Fatalf("progress = %v; a waiting call counted as progress", got)
	}
}

// Erasing must not lift a decision about abuse, so each of them stops it.
func TestTenantErasureIsBlockedByAbuseDecisions_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	other := uuid.NewString()
	stream, otherStream := uuid.NewString(), uuid.NewString()
	owner := func(tenant string) (id string) {
		if err := f.db.QueryRowContext(t.Context(), `INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,$2,true,true) RETURNING id::text`, tenant, tenant+"@erasure.test").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// A closed account takes no new users or streams.
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	for tenant, id := range map[string]string{f.tenant: stream, other: otherStream} {
		f.exec(`INSERT INTO commodore.streams(id,tenant_id,user_id,stream_key,playback_id,internal_name,title) VALUES($1,$2,$3,$4,$5,$6,'s')`, id, tenant, owner(tenant), "sk-"+id[:8], "pb-"+id[:8], id)
	}
	f.exec(`INSERT INTO commodore.wallet_identities(tenant_id,user_id,chain_type,wallet_address) SELECT tenant_id,id,'ethereum','0x00000000000000000000000000000000000000Aa' FROM commodore.users WHERE tenant_id=$1 LIMIT 1`, f.tenant)
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1`, f.tenant)
	codesNow := func() (found []string) {
		t.Helper()
		blockers, err := f.server.erasureBlockers(t.Context(), f.tenant)
		if err != nil {
			t.Fatal(err)
		}
		for _, blocker := range blockers {
			if blocker.GetDetail() == "" {
				t.Errorf("blocker %s names no reason", blocker.GetCode())
			}
			found = append(found, blocker.GetCode())
		}
		return found
	}
	block := func(kind, value string, source any, expires string) {
		f.exec(`INSERT INTO commodore.platform_blocklist(entry_type,value,reason,created_by,source_tenant_id,expires_at) VALUES($1,$2,'abuse','op',$3,`+expires+`)`, kind, value, source)
	}
	clear := func() { f.exec(`DELETE FROM commodore.platform_blocklist`) }
	// Decisions about another account, and ones that ended, do not count.
	f.exec(`INSERT INTO commodore.stream_operator_blocks(stream_id,tenant_id,reason,blocked_by) VALUES($1,$2,'abuse','op')`, otherStream, other)
	f.exec(`INSERT INTO commodore.tenant_watches(tenant_id,reason,added_by,added_at,expires_at) VALUES($1,'abuse','op',NOW()-INTERVAL '2 days',NOW()-INTERVAL '1 day'),($2,'abuse','op',NOW(),NOW()+INTERVAL '1 day')`, f.tenant, other)
	block("email", "someone@else.test", other, "NULL")
	block("email", "owner@erasure.test", nil, "NOW()-INTERVAL '1 hour'")
	if got := codesNow(); len(got) != 0 {
		t.Fatalf("blockers = %q, want none", got)
	}
	clear()
	for name, tc := range map[string]struct {
		decide func()
		lift   func()
		want   string
	}{
		"suspended": {func() {
			f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=NOW(),suspended_by='op',suspension_reason='abuse' WHERE tenant_id=$1`, f.tenant)
		}, func() {
			f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=NULL,suspended_by=NULL,suspension_reason=NULL WHERE tenant_id=$1`, f.tenant)
		}, erasureserver.BlockerSuspended},
		"a blocked stream": {func() {
			f.exec(`INSERT INTO commodore.stream_operator_blocks(stream_id,tenant_id,reason,blocked_by) VALUES($1,$2,'abuse','op')`, stream, f.tenant)
		}, func() { f.exec(`DELETE FROM commodore.stream_operator_blocks WHERE tenant_id=$1`, f.tenant) }, erasureserver.BlockerContained},
		"watched": {func() {
			f.exec(`UPDATE commodore.tenant_watches SET expires_at=NOW()+INTERVAL '1 day' WHERE tenant_id=$1`, f.tenant)
		}, func() { f.exec(`DELETE FROM commodore.tenant_watches WHERE tenant_id=$1`, f.tenant) }, erasureserver.BlockerWatched},
		"an entry that came from the account": {func() { block("signup_cidr", "203.0.113.0/24", f.tenant, "NULL") }, clear, erasureserver.BlockerBlocklisted},
		"an entry with its address":           {func() { block("email", "owner@erasure.test", nil, "NOW()+INTERVAL '1 day'") }, clear, erasureserver.BlockerBlocklisted},
		"an entry with its wallet":            {func() { block("wallet_address", "0x00000000000000000000000000000000000000aa", nil, "NULL") }, clear, erasureserver.BlockerBlocklisted},
	} {
		tc.decide()
		if got := codesNow(); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: blockers = %q, want %s", name, got, tc.want)
		}
		if _, err := f.request(nil); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: request = %v, want a refusal that names %s", name, err, tc.want)
		}
		tc.lift()
	}
	// A decision made after the request holds the account's rows back.
	f.mustRequest()
	block("email", "owner@erasure.test", nil, "NULL")
	f.server.continueTenantErasuresOnce(t.Context())
	if got := f.service("bosun"); got.GetState() != "waiting" || !strings.Contains(got.GetWaitingFor(), erasureserver.BlockerBlocklisted) {
		t.Errorf("bosun = %v, want it waiting for the blocklist entry", got)
	}
	if n := f.count(`SELECT count(*) FROM commodore.users WHERE tenant_id=$1`, f.tenant); n != 2 {
		t.Errorf("users = %d, want both kept", n)
	}
}
