package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type erasePreviewFake struct {
	calls    []string
	auditErr error
	targets  []erasureTarget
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
			{Database: "purser", Table: "purser.billing_invoices", Rule: "keep", Rows: 3, DeletedRows: 1, HeldRows: 2, HeldUntil: until, AnonymisedColumns: []string{"notes"}, Basis: "tax records"},
			{Database: "purser", Table: "purser.grants", Rule: "anonymise", Rows: 2, AnonymisedColumns: []string{"reason"}},
		}}, nil)},
		{Service: "foghorn", Entry: "foghorn-eu", Count: f.counter("foghorn-eu", &erasurepb.CountTenantDataResponse{}, nil)},
		{Service: "periscope-query", Count: f.counter("periscope", &erasurepb.CountTenantDataResponse{Tables: []*erasurepb.TenantDataCount{
			{Database: "clickhouse", Table: "periscope.viewer_events", Rule: "expires", Rows: 9, HeldRows: 9, HeldUntil: until},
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
		"Nothing was erased",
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
			found = found || strings.HasPrefix(line, service+" ") && strings.Contains(line, "not erased")
		}
		if !found {
			t.Errorf("%s is not shown as not erased:\n%s", service, text)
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
		if service.Erasure != "not_erased" {
			t.Errorf("%s = %q", service.Service, service.Erasure)
		}
	}
	invoice := report.Services[1].Tables[0]
	if invoice.WouldDelete != 1 || invoice.Kept != 2 || invoice.KeptUntil != "2034-05-06T00:00:00Z" || invoice.WouldAnonymise != 2 {
		t.Errorf("invoices = %+v", invoice)
	}
	if grants := report.Services[1].Tables[1]; grants.WouldAnonymise != 2 || grants.WouldDelete != 0 {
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

func TestTenantEraseHasNoApply(t *testing.T) {
	cmd := newAdminTenantsEraseCmd()
	for _, name := range []string{"apply", "yes", "force"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Errorf("erase accepts --%s but erases nothing", name)
		}
	}
	cmd.SetArgs([]string{"someone@example.com"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "UUID") {
		t.Errorf("err = %v, want a tenant UUID required", err)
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
