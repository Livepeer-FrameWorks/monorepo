package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/backup"
	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type erasePreviewFake struct {
	calls    []string
	auditErr error
	targets  []erasureTarget
	request  *commodorepb.AccountErasure
}

func (f *erasePreviewFake) Erasure(context.Context, string) (*commodorepb.AccountErasure, error) {
	return f.request, nil
}

func (f *erasePreviewFake) RecordErasurePreview(ctx context.Context, tenantID string) error {
	f.calls = append(f.calls, "audit "+tenantID+" "+ctxkeys.GetJWTToken(ctx))
	return f.auditErr
}

func (f *erasePreviewFake) Targets(context.Context) ([]erasureTarget, error) {
	f.calls = append(f.calls, "targets")
	return f.targets, nil
}

func (f *erasePreviewFake) counter(service string, response *erasurepb.CountTenantDataResponse, err error) func(context.Context, string) (*erasurepb.CountTenantDataResponse, error) {
	return func(_ context.Context, tenantID string) (*erasurepb.CountTenantDataResponse, error) {
		f.calls = append(f.calls, "count "+service+" "+tenantID)
		return response, err
	}
}

func erasePreviewFixture() *erasePreviewFake {
	f := &erasePreviewFake{}
	until := timestamppb.New(time.Date(2034, 5, 6, 0, 0, 0, 0, time.UTC))
	f.targets = []erasureTarget{
		{Service: "commodore", Count: f.counter("commodore", &erasurepb.CountTenantDataResponse{
			Tables:   []*erasurepb.TenantDataCount{{Database: "commodore", Table: "commodore.streams", Rule: "delete", Rows: 4, DeletedRows: 4}},
			Blockers: []*erasurepb.ErasureBlocker{{Code: "account_open", Detail: "the account is not closed"}},
		}, nil)},
		{Service: "purser", Count: f.counter("purser", &erasurepb.CountTenantDataResponse{Tables: []*erasurepb.TenantDataCount{
			{Database: "purser", Table: "purser.billing_invoices", Rule: "keep", Rows: 3, DeletedRows: 1, HeldRows: 2, HeldUntil: until, AnonymisedColumns: []string{"notes"}, AnonymisedRows: 2, Basis: "tax records"},
			{Database: "purser", Table: "purser.grants", Rule: "anonymise", Rows: 2, AnonymisedColumns: []string{"reason"}, AnonymisedRows: 1},
			{Database: "purser", Table: "purser.platform_blocklist", Rule: "keep", Rows: 3, HeldRows: 3, UndatedRows: 2, HeldUntil: until, Basis: "abuse"},
		}}, nil)},
		{Service: "foghorn", Entry: "foghorn-eu", Count: f.counter("foghorn-eu", &erasurepb.CountTenantDataResponse{}, nil)},
		{Service: "periscope-query", Count: f.counter("periscope", &erasurepb.CountTenantDataResponse{Tables: []*erasurepb.TenantDataCount{
			{Database: "clickhouse", Table: "periscope.viewer_events", Rule: "expires", Rows: 9, HeldRows: 9, HeldUntil: until},
			{Database: "clickhouse", Table: "periscope.routing_decisions", Rule: "delete", Rows: 7, DeletedRows: 4, HeldRows: 3, AnonymisedRows: 3, AnonymisedColumns: []string{"tenant_id"}},
		}}, nil)},
		{Service: "skipper", NotDeployed: true},
	}
	return f
}

func TestTenantErasePreviewShowsWhatWouldHappenAndErasesNothing(t *testing.T) {
	f := erasePreviewFixture()
	var out bytes.Buffer
	if err := runTenantErasePreview(t.Context(), &out, f, "jwt", toolTenant, false); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "audit "+toolTenant+" jwt" {
		t.Fatalf("calls = %v, want the audit first", f.calls)
	}
	text := out.String()
	for _, want := range []string{
		"This is a preview", "No erasure was requested",
		"would keep 1 until 2034-05-06 and 2 without an end (abuse)", "would delete 4; would anonymise tenant_id in 3",
		"account_open", "the account is not closed",
		"commodore.streams", "purser.billing_invoices", "2034-05-06", "tax records", "notes", "purser.grants", "periscope.viewer_events",
		"foghorn-eu", "skipper", "not deployed", "network-observer", "not counted",
		"dvr/{tenant}/", "domain.events", "chatwoot",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	for _, service := range []string{"commodore", "purser", "foghorn-eu", "periscope-query", "network-observer"} {
		found := false
		for line := range strings.Lines(text) {
			found = found || strings.HasPrefix(line, service+" ") && strings.Contains(line, "not requested")
		}
		if !found {
			t.Errorf("%s is not shown as not requested:\n%s", service, text)
		}
	}
}

func TestTenantErasePreviewJSON(t *testing.T) {
	f := erasePreviewFixture()
	var out bytes.Buffer
	if err := runTenantErasePreview(t.Context(), &out, f, "jwt", toolTenant, true); err != nil {
		t.Fatal(err)
	}
	var report erasurePreview
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.TenantID != toolTenant || !report.PreviewOnly || len(report.Blockers) != 1 || report.Blockers[0].Service != "commodore" || len(report.Stores) == 0 || len(report.NotTraceable) == 0 {
		t.Fatalf("report = %+v", report)
	}
	for _, service := range report.Services {
		if service.Erasure != "not_requested" {
			t.Errorf("%s = %q", service.Service, service.Erasure)
		}
	}
	invoice := report.Services[1].Tables[0]
	if invoice.WouldDelete != 1 || invoice.Kept != 2 || invoice.KeptUntil != "2034-05-06T00:00:00Z" || invoice.WouldAnonymise != 2 {
		t.Errorf("invoices = %+v", invoice)
	}
	if grants := report.Services[1].Tables[1]; grants.WouldAnonymise != 1 || grants.WouldDelete != 0 {
		t.Errorf("grants = %+v", grants)
	}
	if events := report.Services[3].Tables[0]; events.Expires != 9 || events.ExpiresBy == "" || events.Kept != 0 {
		t.Errorf("events = %+v", events)
	}
}

func TestTenantErasePreviewFailsWhenAServiceIsNotCounted(t *testing.T) {
	f := erasePreviewFixture()
	f.targets[1].Count = f.counter("purser", nil, errors.New("offline"))
	f.targets[2] = erasureTarget{Service: "foghorn", Entry: "foghorn-eu", Err: errors.New("no route")}
	f.targets[3].Count = f.counter("periscope", nil, status.Error(codes.Unimplemented, "unknown service"))
	var out bytes.Buffer
	err := runTenantErasePreview(t.Context(), &out, f, "jwt", toolTenant, false)
	if err == nil || !strings.Contains(err.Error(), "purser, foghorn-eu, periscope-query") {
		t.Fatalf("err = %v, want the uncounted services named", err)
	}
	for _, want := range []string{"offline", "no route", "older release", "commodore.streams"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestTenantErasePreviewReadsNothingWithoutSessionOrAudit(t *testing.T) {
	f := erasePreviewFixture()
	var out bytes.Buffer
	if err := runTenantErasePreview(t.Context(), &out, f, "", toolTenant, false); err == nil || len(f.calls) != 0 {
		t.Fatalf("without a session: err = %v, calls = %v", err, f.calls)
	}
	f.auditErr = errors.New("audit offline")
	if err := runTenantErasePreview(t.Context(), &out, f, "jwt", toolTenant, false); !errors.Is(err, f.auditErr) || len(f.calls) != 1 || out.Len() != 0 {
		t.Fatalf("without an audit entry: err = %v, calls = %v, output %q", err, f.calls, out.String())
	}
}

func erasureRequestFixture() *commodorepb.AccountErasure {
	at := timestamppb.New(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC))
	remaining := int64(4)
	return &commodorepb.AccountErasure{
		Id: "99999999-0000-4000-8000-000000000001", State: "erasing", Reference: "case-17", VerificationMethod: "signed letter", RequestedAt: at, StartedAt: at, ProgressedAt: at,
		Services: []*commodorepb.AccountErasureService{
			{Service: "periscope-query", Stage: 1, State: "completed", RowsDeleted: 12, RowsKept: 3, KeptUntil: at, CompletedAt: at},
			{Service: "media", Stage: 1, State: "waiting", WaitingFor: "not erased: recordings", Unconfirmed: "cell-b edge-7: 3 edge_copy, evicted"},
			{Service: "chatwoot", Stage: 1, State: "waiting", WaitingFor: "not erased: nothing erases this store yet"},
			{Service: "purser", Stage: 2, State: "pending", RowsRemaining: &remaining, Failures: 3, LastError: "connection refused"},
		},
	}
}

// What a service has erased comes from the request, not from the command.
func TestTenantErasePreviewShowsTheStateOfTheRequest(t *testing.T) {
	f := erasePreviewFixture()
	f.request = erasureRequestFixture()
	var out bytes.Buffer
	if err := runTenantErasePreview(t.Context(), &out, f, "jwt", toolTenant, true); err != nil {
		t.Fatal(err)
	}
	var report erasurePreview
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"periscope-query": "waiting_for_the_last_count", "foghorn-eu": "waiting", "purser": "not_erased", "chatwoot": "waiting"}
	for _, service := range report.Services {
		if expected, checked := want[service.Service]; checked && service.Erasure != expected {
			t.Errorf("%s = %q, want %q", service.Service, service.Erasure, expected)
		}
	}
	for _, store := range report.Stores {
		if expected, checked := want[store.Name]; checked && store.Erasure != expected {
			t.Errorf("%s = %q, want %q", store.Name, store.Erasure, expected)
		}
	}
}

type tenantEraseFake struct {
	calls   []string
	request *commodorepb.AccountErasure
	sent    *commodorepb.AdminEraseTenantRequest
	err     error
}

func (f *tenantEraseFake) Erasure(context.Context, string) (*commodorepb.AccountErasure, error) {
	f.calls = append(f.calls, "state")
	return f.request, nil
}

func (f *tenantEraseFake) TenantName(context.Context, string) (string, error) {
	f.calls = append(f.calls, "name")
	return "Acme Live", nil
}

func (f *tenantEraseFake) Erase(_ context.Context, req *commodorepb.AdminEraseTenantRequest) (*commodorepb.AccountErasure, error) {
	f.calls, f.sent = append(f.calls, "erase"), req
	return erasureRequestFixture(), f.err
}

func runEraseApply(t *testing.T, f *tenantEraseFake, typed string, opts tenantEraseOptions) (string, string, error) {
	t.Helper()
	cmd := newAdminTenantsEraseCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(typed))
	cmd.SetContext(t.Context())
	err := runTenantErase(cmd, f, "jwt", toolTenant, opts, false)
	return out.String(), errOut.String(), err
}

func TestTenantEraseSendsTheTypedNameReferenceAndVerification(t *testing.T) {
	f := &tenantEraseFake{}
	out, prompt, err := runEraseApply(t, f, "Acme Live\n", tenantEraseOptions{Reference: "case-17", VerifiedBy: "signed letter"})
	if err != nil {
		t.Fatal(err)
	}
	if f.sent.GetTenantId() != toolTenant || f.sent.GetTenantName() != "Acme Live" || f.sent.GetReference() != "case-17" || f.sent.GetVerificationMethod() != "signed letter" {
		t.Errorf("sent %v", f.sent)
	}
	if !strings.Contains(prompt, "Acme Live") || !strings.Contains(prompt, "cannot be undone") {
		t.Errorf("prompt = %q", prompt)
	}
	for _, want := range []string{"case-17", "not complete", "media", "not erased: recordings", "deletion not confirmed: cell-b edge-7", "connection refused", "4"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestTenantEraseRefusals(t *testing.T) {
	complete := tenantEraseOptions{Reference: "case-17", VerifiedBy: "signed letter"}
	for name, tc := range map[string]struct {
		typed, want string
		opts        tenantEraseOptions
	}{
		"no reference":      {"Acme Live\n", "--reference", tenantEraseOptions{VerifiedBy: "letter"}},
		"no verification":   {"Acme Live\n", "--verified-by", tenantEraseOptions{Reference: "case-17"}},
		"address reference": {"Acme Live\n", "e-mail address", tenantEraseOptions{Reference: "ada@example.com", VerifiedBy: "letter"}},
		"another name":      {"acme live\n", "name", complete},
		"yes without name":  {"", "--tenant-name", tenantEraseOptions{Reference: "case-17", VerifiedBy: "letter", Yes: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &tenantEraseFake{}
			_, _, err := runEraseApply(t, f, tc.typed, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) || slices.Contains(f.calls, "erase") {
				t.Fatalf("err = %v, calls = %v, want %q and no erasure", err, f.calls, tc.want)
			}
		})
	}
}

// The name is gone once Quartermaster is erased, so a repeated command shows
// the request it finds instead of asking for it.
func TestTenantEraseShowsAnExistingRequest(t *testing.T) {
	f := &tenantEraseFake{request: erasureRequestFixture()}
	out, _, err := runEraseApply(t, f, "", tenantEraseOptions{Reference: "case-17", VerifiedBy: "signed letter"})
	if err != nil || slices.Contains(f.calls, "erase") || slices.Contains(f.calls, "name") || !strings.Contains(out, "case-17") {
		t.Fatalf("err = %v, calls = %v, output %q", err, f.calls, out)
	}
	if _, _, err = runEraseApply(t, f, "", tenantEraseOptions{Reference: "case-18", VerifiedBy: "letter"}); err == nil || !strings.Contains(err.Error(), "case-17") {
		t.Fatalf("another reference: err = %v", err)
	}
}

func TestTenantEraseSettlesNamedBlockers(t *testing.T) {
	settle := []string{"suspended=case closed", "blocklisted:11111111-1111-1111-1111-111111111111=reason, with = and comma"}
	opts := tenantEraseOptions{Reference: "case-17", VerifiedBy: "signed letter", Settle: settle}
	for name, f := range map[string]*tenantEraseFake{"new request": {}, "recorded request": {request: erasureRequestFixture()}} {
		if _, _, err := runEraseApply(t, f, "Acme Live\n", opts); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := f.sent.GetSettlements()
		if len(got) != 2 || got[0].GetBlocker() != "suspended" || got[0].GetReason() != "case closed" ||
			got[1].GetBlocker() != "blocklisted:11111111-1111-1111-1111-111111111111" || got[1].GetReason() != "reason, with = and comma" {
			t.Errorf("%s: settlements = %v", name, got)
		}
		if f.sent.GetReference() != "case-17" {
			t.Errorf("%s: sent %v", name, f.sent)
		}
	}
	for _, bad := range []string{"suspended", "suspended= ", "=reason", "suspended=ask a@b.test"} {
		f := &tenantEraseFake{}
		opts.Settle = []string{bad}
		if _, _, err := runEraseApply(t, f, "Acme Live\n", opts); err == nil || len(f.calls) != 0 {
			t.Errorf("%q: err = %v, calls = %v", bad, err, f.calls)
		}
	}
}

func TestTenantEraseStatusShowsSettledBlockersAndOutsideSystems(t *testing.T) {
	request := erasureRequestFixture()
	request.Settlements = []*commodorepb.ErasureSettlement{{Blocker: "suspended", Reason: "case closed", SettledBy: "op"}}
	request.Services = append(request.Services,
		&commodorepb.AccountErasureService{Service: "mollie", State: "completed", NotApplicable: true},
		&commodorepb.AccountErasureService{Service: "stripe", State: "completed", KeptOutside: "payments and invoices"})
	var out bytes.Buffer
	if err := renderErasureStatus(&out, toolTenant, request, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Settled suspended", "case closed", "not applicable", "still there: payments and invoices"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
}

func TestTenantEraseStatus(t *testing.T) {
	var out bytes.Buffer
	if err := renderErasureStatus(&out, toolTenant, erasureRequestFixture(), true); err != nil {
		t.Fatal(err)
	}
	var report erasureStatusReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Complete || report.Reference != "case-17" || len(report.Services) != 4 || report.Services[0].Erasure != "waiting_for_the_last_count" ||
		report.Services[3].Remaining == nil || *report.Services[3].Remaining != 4 || report.Services[1].WaitingFor == "" {
		t.Fatalf("report = %+v", report)
	}
	if err := renderErasureStatus(&out, toolTenant, nil, false); err == nil || !strings.Contains(err.Error(), "no erasure") {
		t.Fatalf("without a request: err = %v", err)
	}
}

func TestTenantEraseArguments(t *testing.T) {
	for _, args := range [][]string{{"someone@example.com"}, {"status", "someone@example.com"}} {
		cmd := newAdminTenantsEraseCmd()
		cmd.SetArgs(args)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "UUID") {
			t.Errorf("%v: err = %v, want a tenant UUID required", args, err)
		}
	}
	cmd := newAdminTenantsEraseCmd()
	cmd.SetArgs([]string{toolTenant, "--reference", "case-17"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--apply") {
		t.Errorf("--reference without --apply: err = %v", err)
	}
}

func TestReasonWithAnEmailAddressIsWarnedAbout(t *testing.T) {
	for reason, want := range map[string]bool{"asked by ada@example.com": true, "case-17": false, "2 @ 3 euro": false} {
		cmd := newAdminTenantsDeactivateCmd()
		var errOut bytes.Buffer
		cmd.SetErr(&errOut)
		if err := cmd.Flags().Set("reason", reason); err != nil {
			t.Fatal(err)
		}
		// The root runs this for every command.
		if err := NewRootCmd().PersistentPreRunE(cmd, nil); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(errOut.String(), "e-mail address"); got != want {
			t.Errorf("%q: warned = %v, want %v (%q)", reason, got, want, errOut.String())
		}
	}
}

// Every database with erasure rules is counted by one service or named as not
// counted.
func TestErasurePreviewCoversEveryRegisteredDatabase(t *testing.T) {
	want, err := erasure.Databases()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, service := range erasureServices {
		got = append(got, service.databases...)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("services cover %v, registry has %v", got, want)
	}
}

func TestErasureEntriesFollowTheManifest(t *testing.T) {
	manifest := &inventory.Manifest{Services: map[string]inventory.ServiceConfig{
		"foghorn-us": {Enabled: true, Deploy: "foghorn"}, "foghorn-eu": {Enabled: true, Deploy: "foghorn"},
		"foghorn-old": {Deploy: "foghorn"}, "purser": {Enabled: true}, "skipper": {},
	}}
	for service, want := range map[string][]string{"foghorn": {"foghorn-eu", "foghorn-us"}, "purser": {"purser"}, "skipper": nil, "lookout": nil} {
		if got := erasureEntries(manifest, service); !slices.Equal(got, want) {
			t.Errorf("%s entries = %v, want %v", service, got, want)
		}
	}
	if got := erasureEntries(nil, "foghorn"); !slices.Equal(got, []string{""}) {
		t.Errorf("entries without a manifest = %q, want the service itself", got)
	}
}

// erasedByServicesFixture is a request whose services and last count are done.
func erasedByServicesFixture() *commodorepb.AccountErasure {
	request := erasureRequestFixture()
	at := request.GetRequestedAt()
	request.Services = []*commodorepb.AccountErasureService{
		{Service: "purser", Stage: 2, State: "completed", CompletedAt: at},
		{Service: "recount", Stage: 5, State: "completed", CompletedAt: at},
		{Service: "backups", Stage: 6, State: "completed", NeedsConfirmation: true, Unconfirmed: "no service can look there"},
		{Service: "metrics", Stage: 6, State: "completed", NeedsConfirmation: true, Unconfirmed: "no service can look there"},
	}
	return request
}

// A backup from before the account was gone keeps the request open: the command
// names it, deletes nothing and sends no confirmation.
func TestTenantEraseConfirmsBackupsOnlyWhenNoneIsLeft(t *testing.T) {
	root := t.TempDir()
	gone := erasedByServicesFixture().GetRequestedAt().AsTime()
	oldSet := filepath.Join(root, backup.SetName(gone.Add(-time.Hour)))
	for _, dir := range []string{oldSet, filepath.Join(root, backup.SetName(gone.Add(time.Hour)))} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	opts := tenantEraseOptions{Reference: "case-17", VerifiedBy: "signed letter", Settle: []string{"backups=listed them"}}
	f := &tenantEraseFake{request: erasedByServicesFixture()}
	if _, _, err := runEraseApply(t, f, "", opts); err == nil || !strings.Contains(err.Error(), "--backups") {
		t.Fatalf("without a location: %v", err)
	}
	opts.Backups = []string{root}
	_, listed, err := runEraseApply(t, f, "", opts)
	if err == nil || slices.Contains(f.calls, "erase") || !strings.Contains(listed, oldSet) || strings.Contains(listed, backup.SetName(gone.Add(time.Hour))) {
		t.Fatalf("err = %v, calls = %v, listed %q; want only the older backup named and nothing sent", err, f.calls, listed)
	}
	if _, statErr := os.Stat(oldSet); statErr != nil {
		t.Fatalf("the command removed a backup: %v", statErr)
	}
	if err = os.Remove(oldSet); err != nil {
		t.Fatal(err)
	}
	if _, _, err = runEraseApply(t, f, "", opts); err != nil {
		t.Fatal(err)
	}
	if got := f.sent.GetSettlements(); len(got) != 1 || got[0].GetBlocker() != "backups" || len(got[0].GetCheckedLocations()) != 1 || !strings.Contains(got[0].GetCheckedLocations()[0], root) {
		t.Fatalf("sent %v", f.sent)
	}
	opts.Backups = []string{filepath.Join(root, "missing")}
	if _, _, err = runEraseApply(t, f, "", opts); err == nil {
		t.Error("a location that does not exist was confirmed")
	}
	f = &tenantEraseFake{request: erasureRequestFixture()}
	opts.Backups = []string{root}
	if _, _, err = runEraseApply(t, f, "", opts); err == nil || slices.Contains(f.calls, "erase") {
		t.Errorf("before the services finished: err = %v, calls = %v", err, f.calls)
	}
}

func TestTenantEraseRunsAgainAfterARestore(t *testing.T) {
	for name, f := range map[string]*tenantEraseFake{"recorded request": {request: erasedByServicesFixture()}, "request lost in the restore": {}} {
		if _, _, err := runEraseApply(t, f, "Acme Live\n", tenantEraseOptions{Reference: "case-17", VerifiedBy: "signed letter", Again: true}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !f.sent.GetAgain() || f.sent.GetTenantName() != "Acme Live" || f.sent.GetReference() != "case-17" {
			t.Errorf("%s: sent %v", name, f.sent)
		}
	}
}

// The status tells apart what the platform erased and what a person confirmed,
// and says what to look at for the rest.
func TestTenantEraseStatusNamesWhatNeedsAConfirmation(t *testing.T) {
	request := erasedByServicesFixture()
	at := request.GetRequestedAt()
	request.Settlements = []*commodorepb.ErasureSettlement{
		{Blocker: "metrics", Reason: "15 days have passed", SettledBy: "op-1", SettledAt: at},
		{Blocker: "backups", Reason: "none", SettledBy: "op-1", SettledAt: at, SupersededAt: at},
	}
	var out bytes.Buffer
	if err := renderErasureStatus(&out, toolTenant, request, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Operator op-1 confirmed metrics", "15 days have passed", "confirmed by the operator", "needs confirmation", "no longer valid",
		"Look at: Every location", "--settle 'backups=<what you checked>' --backups <location>",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "--settle 'metrics") {
		t.Errorf("the confirmed store is asked for again:\n%s", out.String())
	}
	if got := erasureStateOf(request, "purser"); got != "erased" {
		t.Errorf("purser = %q", got)
	}
	request.Services[1].State = "pending"
	if got := erasureStateOf(request, "purser"); got != "waiting_for_the_last_count" {
		t.Errorf("purser before the last count = %q; late events can still bring rows back", got)
	}
}
