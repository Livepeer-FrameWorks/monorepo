//go:build schema_verify

package grpc

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var erasureStores = []string{"backups", "language models", "metrics", "operator notifications", "search providers", "service logs"}

// withOpenStores leaves the stores to an operator, as in production.
func (f *erasureFixture) withOpenStores() {
	for _, name := range erasureStores {
		delete(f.server.erasers, name)
	}
	f.server.outsideErasers["language models"] = OutsideSystem(erasureserver.ConfirmedByOperator("requests kept by", func() []string { return []string{"anthropic"} }))
	f.server.outsideErasers["search providers"] = OutsideSystemNotInUse
}

func (f *erasureFixture) confirm(name, reason string, locations ...string) error {
	_, err := f.request(func(req *commodorepb.AdminEraseTenantRequest) {
		req.Settlements = []*commodorepb.ErasureSettlement{{Blocker: name, Reason: reason, CheckedLocations: locations}}
	})
	return err
}

func wantRefusal(t *testing.T, what string, err error, code codes.Code, names ...string) {
	t.Helper()
	if status.Code(err) != code {
		t.Errorf("%s: %v, want %s", what, err, code)
	}
	for _, name := range names {
		if err != nil && !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %q does not name %q", what, err, name)
		}
	}
}

// Stores that no code can read end in a confirmation of each by name, and the
// request completes only with the last one.
func TestTenantErasureCompletesWhenEveryStoreIsConfirmed_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.withOpenStores()
	wantRefusal(t, "with the request", f.confirm("metrics", "15 days have passed"), codes.FailedPrecondition, "metrics")
	f.media.left = []MediaRemaining{{Cell: "cell-a", Kind: "upload", Count: 1}}
	f.mustRequest()
	f.server.continueTenantErasuresOnce(t.Context())
	wantRefusal(t, "before the services finished", f.confirm("metrics", "15 days have passed"), codes.FailedPrecondition, "media", "purser")

	f.media.left = nil
	f.due()
	f.server.continueTenantErasuresOnce(t.Context())
	if got := f.service("recount"); got.GetState() == "completed" {
		t.Fatal("the recount ran before consumers refuse events of the account")
	}
	wantRefusal(t, "before the recount", f.confirm("metrics", "15 days have passed"), codes.FailedPrecondition, "recount")
	f.run()
	if got := f.state(); got.GetState() != "erasing" {
		t.Fatalf("state = %s with every store open", got.GetState())
	}
	if got := f.service("metrics"); !got.GetNeedsConfirmation() || got.GetUnconfirmed() == "" || got.GetRowsDeleted() != 0 {
		t.Fatalf("metrics = %v, want it to need a confirmation", got)
	}
	if got := f.service("search providers"); got.GetNeedsConfirmation() || !got.GetNotApplicable() {
		t.Fatalf("search providers = %v, want not applicable", got)
	}
	wantRefusal(t, "all at once", f.confirm("all", "checked"), codes.InvalidArgument)
	wantRefusal(t, "no reason", f.confirm("metrics", ""), codes.InvalidArgument)
	wantRefusal(t, "a store that is not used", f.confirm("search providers", "checked"), codes.FailedPrecondition)
	wantRefusal(t, "a service that erased", f.confirm("bosun", "checked"), codes.FailedPrecondition)
	wantRefusal(t, "backups without a location", f.confirm("backups", "none left"), codes.InvalidArgument)

	for i, name := range []string{"backups", "language models", "metrics", "operator notifications", "service logs"} {
		if got := f.state(); got.GetState() != "erasing" {
			t.Fatalf("state = %s with %d of 5 stores confirmed", got.GetState(), i)
		}
		var locations []string
		if name == "backups" {
			locations = []string{"s3://backups/platform"}
		}
		if err := f.confirm(name, "checked "+name, locations...); err != nil {
			t.Fatalf("confirm %s: %v", name, err)
		}
		if i == 0 {
			wantRefusal(t, "twice", f.confirm(name, "again", locations...), codes.FailedPrecondition)
		}
	}
	got := f.state()
	if got.GetState() != "completed" || got.GetCompletedAt() == nil || len(got.GetSettlements()) != 5 {
		t.Fatalf("erasure = %v", got)
	}
	if first := got.GetSettlements()[0]; first.GetBlocker() != "backups" || first.GetReason() != "checked backups" || first.GetSettledBy() != "operator-1" ||
		first.GetSettledAt() == nil || !slices.Equal(first.GetCheckedLocations(), []string{"s3://backups/platform"}) {
		t.Errorf("confirmation = %v", first)
	}
	if metrics := f.service("metrics"); !metrics.GetNeedsConfirmation() || metrics.GetRowsDeleted() != 0 {
		t.Errorf("metrics = %v; a confirmed store must not look erased by the platform", metrics)
	}
	if n := f.count(`SELECT count(*) FROM commodore.operator_account_audit WHERE tenant_id=$1 AND action='erasure_settled' AND actor_user_id='operator-1'`, f.tenant); n != 5 {
		t.Errorf("%d audit entries, want one for each confirmation", n)
	}
	wantRefusal(t, "after the end", f.confirm("metrics", "late"), codes.FailedPrecondition)
}

// Only a person knows whether a service that this platform does not run holds
// something. Its confirmation lets the later services go on.
func TestTenantErasureContinuesWithoutAServiceOnceConfirmed_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	delete(f.server.erasers, "skipper")
	f.mustRequest()
	f.server.continueTenantErasuresOnce(t.Context())
	if got := f.service("skipper"); got.GetState() != "waiting" || !got.GetNeedsConfirmation() {
		t.Fatalf("skipper = %v", got)
	}
	if err := f.confirm("skipper", "this platform never ran it"); err != nil {
		t.Fatal(err)
	}
	f.run()
	if got := f.state(); got.GetState() != "completed" || f.service("skipper").GetUnconfirmed() == "" {
		t.Fatalf("erasure = %v", got)
	}
}

// After a restore the request, if it survived, says completed while the data is
// back. Running it again erases it again, and asks for every store again.
func TestTenantErasureRunsAgain_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.withOpenStores()
	closed := 0
	f.server.closeAtQuartermaster = func(context.Context, string) error { closed++; return nil }
	f.mustRequest()
	f.run()
	for _, name := range []string{"language models", "metrics", "operator notifications", "service logs"} {
		if err := f.confirm(name, "checked"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.confirm("backups", "none left", "/backups"); err != nil {
		t.Fatal(err)
	}
	first := f.state()
	if first.GetState() != "completed" {
		t.Fatalf("erasure = %v", first)
	}
	again := func(req *commodorepb.AdminEraseTenantRequest) { req.Again = true }
	f.server.authorityTenantSource = erasureTenants{"erased-" + f.tenant[:8]}
	_, err := f.request(func(req *commodorepb.AdminEraseTenantRequest) { again(req); req.Reference = "T-2" })
	wantRefusal(t, "another reference", err, codes.AlreadyExists)
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	_, err = f.request(func(req *commodorepb.AdminEraseTenantRequest) { again(req); req.TenantName = "erased-" + f.tenant[:8] })
	wantRefusal(t, "a restored account that is open", err, codes.FailedPrecondition)
	f.exec(`INSERT INTO commodore.users(tenant_id,email,is_active,verified) VALUES($1,'owner@erasure.test',false,true)`, f.tenant)
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1`, f.tenant)
	f.calls = nil
	got, err := f.request(func(req *commodorepb.AdminEraseTenantRequest) { again(req); req.TenantName = "erased-" + f.tenant[:8] })
	if err != nil {
		t.Fatal(err)
	}
	if got.GetId() != first.GetId() || got.GetState() != "requested" || got.GetRepeatedBy() != "operator-1" || got.GetRepeatedAt() == nil || closed != 1 {
		t.Fatalf("repeated request = %v, Quartermaster closed %d times", got, closed)
	}
	if len(got.GetSettlements()) != 5 || got.GetSettlements()[0].GetSupersededAt() == nil {
		t.Errorf("settlements = %v, want the old confirmations kept as superseded", got.GetSettlements())
	}
	f.run()
	f.run()
	if n := f.count(`SELECT count(*) FROM commodore.users WHERE tenant_id=$1`, f.tenant); n != 0 {
		t.Error("the restored user is still there")
	}
	if !slices.Contains(f.calls, "purser") || f.state().GetState() != "erasing" {
		t.Errorf("state = %s after calls %v; want every service asked and the stores open again", f.state().GetState(), f.calls)
	}
	if err = f.confirm("metrics", "checked again"); err != nil {
		t.Errorf("confirm after the repetition: %v", err)
	}
}

// Rows that a law keeps are erased when their date passes, long after the
// request completed.
func TestTenantErasureDeletesKeptRowsWhenTheirDatePasses_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	kept := func(rows, deleted int64, next time.Time) *erasurepb.EraseTenantDataResponse {
		answer := erasedAll(deleted)
		answer.RowsKept = rows
		if rows > 0 {
			answer.KeptUntil, answer.KeptNext = timestamppb.New(next), timestamppb.New(next)
		}
		return answer
	}
	f.services["purser"].answers = []any{kept(7, 0, time.Now().Add(24*time.Hour))}
	f.mustRequest()
	f.run()
	if got := f.service("purser"); f.state().GetState() != "completed" || got.GetRowsKept() != 7 || got.GetKeptNext() == nil {
		t.Fatalf("purser = %v", got)
	}
	f.calls = nil
	f.server.continueTenantErasuresOnce(t.Context())
	if len(f.calls) != 0 {
		t.Fatalf("called %v before the date", f.calls)
	}
	f.exec(`UPDATE commodore.account_erasure_services SET kept_next=NOW()-INTERVAL '1 minute',retry_after=NULL WHERE service='purser'`)
	if open, err := f.server.confirmErasure(t.Context(), f.state().GetId(), f.tenant); err != nil || len(open) != 0 {
		t.Fatalf("Purser would refuse: %v, %v", open, err)
	}
	f.services["purser"].answers = []any{&erasurepb.EraseTenantDataResponse{RowsDeleted: 500}, kept(0, 7, time.Time{})}
	f.server.continueTenantErasuresOnce(t.Context())
	got := f.service("purser")
	if !slices.Equal(f.calls, []string{"purser", "purser"}) || got.GetRowsKept() != 0 || got.GetKeptNext() != nil || got.GetKeptUntil() != nil || got.GetRowsDeleted() != 507 {
		t.Errorf("calls %v, purser = %v; want the kept rows gone", f.calls, got)
	}
	if f.state().GetState() != "completed" {
		t.Errorf("state = %s", f.state().GetState())
	}
}

// A call that ran out of time goes on where it stopped. One that got nowhere is
// a failure and waits before the next.
func TestTenantErasureResumesAndBacksOff_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.services["bosun"].answers = []any{
		&erasurepb.EraseTenantDataResponse{ResumeAt: "bosun/webhook_deliveries"},
		&erasurepb.EraseTenantDataResponse{ResumeAt: "bosun/webhook_endpoints"},
		&erasurepb.EraseTenantDataResponse{ResumeAt: "bosun/webhook_endpoints"},
	}
	f.mustRequest()
	f.server.continueTenantErasuresOnce(t.Context())
	if got := f.services["bosun"].resumed; !slices.Equal(got, []string{"", "bosun/webhook_deliveries", "bosun/webhook_endpoints"}) {
		t.Fatalf("resumed at %q; want each call to go on, and a stop after the one that got nowhere", got)
	}
	if got := f.service("bosun"); got.GetFailures() != 1 || !strings.Contains(got.GetLastError(), "bosun/webhook_endpoints") {
		t.Fatalf("bosun = %v", got)
	}
}

func TestErasureAuthorityConfirmsOnlyTheOpenRequest_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	authority := erasureAuthority{server: f.server}
	service := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
	ask := func(ctx context.Context, request, tenant string) (*erasurepb.ConfirmErasureResponse, error) {
		return authority.ConfirmErasure(ctx, &erasurepb.ConfirmErasureRequest{RequestId: request, TenantId: tenant})
	}
	_, err := ask(service, uuid.NewString(), f.tenant)
	wantRefusal(t, "a closed account without a request", err, codes.FailedPrecondition)
	f.mustRequest()
	id := f.state().GetId()
	if got, askErr := ask(service, id, f.tenant); askErr != nil || len(got.GetBlockers()) != 0 {
		t.Fatalf("the open request = %v, %v", got, askErr)
	}
	_, err = ask(service, uuid.NewString(), f.tenant)
	wantRefusal(t, "another request", err, codes.FailedPrecondition)
	_, err = ask(service, id, uuid.NewString())
	wantRefusal(t, "another account", err, codes.FailedPrecondition)
	_, err = ask(service, id, uuid.Nil.String())
	wantRefusal(t, "the nil account", err, codes.InvalidArgument)
	_, err = ask(erasureOperator(t.Context()), id, f.tenant)
	wantRefusal(t, "a user", err, codes.PermissionDenied)
	_, err = authority.ListErasedTenants(erasureOperator(t.Context()), nil)
	wantRefusal(t, "the list for a user", err, codes.PermissionDenied)

	if got, listErr := authority.ListErasedTenants(service, nil); listErr != nil || len(got.GetTenantIds()) != 0 {
		t.Fatalf("erased accounts = %v, %v before the services finished", got, listErr)
	}
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	if got, askErr := ask(service, id, f.tenant); askErr != nil || len(got.GetBlockers()) != 1 {
		t.Fatalf("an account that is open again = %v, %v; want a blocker", got, askErr)
	}
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1`, f.tenant)
	f.run()
	if got, listErr := authority.ListErasedTenants(service, nil); listErr != nil || !slices.Equal(got.GetTenantIds(), []string{f.tenant}) {
		t.Fatalf("erased accounts = %v, %v", got, listErr)
	}
	_, err = ask(service, id, f.tenant)
	wantRefusal(t, "the completed request", err, codes.FailedPrecondition)
}
