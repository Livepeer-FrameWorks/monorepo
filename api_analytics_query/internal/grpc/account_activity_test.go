package grpc

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var activityColumns = []string{"at", "key", "tenant", "kind", "network", "actor", "user", "rtype", "rid", "detail", "n"}

func TestListAccountActivityAdmitsOnlyServiceAndOperators(t *testing.T) {
	server, _ := denialsServer(t)
	for name, ctx := range map[string]context.Context{
		"no auth": t.Context(), "tenant session": denialsCaller(t, "jwt", false),
		"api token": denialsCaller(t, "api_token", false), "operator's api token": denialsCaller(t, "api_token", true),
	} {
		if _, err := server.ListAccountActivity(ctx, &periscopepb.ListAccountActivityRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	now := time.Now()
	for name, req := range map[string]*periscopepb.ListAccountActivityRequest{
		"inverted window": {Since: timestamppb.New(now), Until: timestamppb.New(now.Add(-time.Hour))},
		"window too long": {Since: timestamppb.New(now.Add(-91 * 24 * time.Hour)), Until: timestamppb.New(now)},
		"broken cursor":   {Cursor: "not-a-cursor"},
		"unknown action":  {Action: "nothing"},
		"unknown result":  {Result: "maybe"},
		"broken tenant":   {TenantId: "tenant-1"},
	} {
		if _, err := server.ListAccountActivity(denialsCaller(t, "jwt", true), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
}

// A page ends with a cursor only when a further row exists, and the next page
// keeps the window and the filters.
func TestListAccountActivityPagesAndTranslates(t *testing.T) {
	server, mock := denialsServer(t)
	ctx := denialsCaller(t, "jwt", true)
	until := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	since := until.Add(-time.Hour)
	at := since.UnixMilli()
	mock.ExpectQuery(`(?s)periscope\.api_events.*periscope\.authorization_denials.*periscope\.api_auth_failures.*periscope\.ingest_refusals.*LIMIT 1 BY key, tenant`).
		WillReturnRows(sqlmock.NewRows(activityColumns).
			AddRow(at, "a", denialsTenant, "auth_login_failed", "192.0.2.0/24", "", "user-1", "user", "user-1", "password", uint32(1)).
			AddRow(at+1, "b", "", "signup_refused", "192.0.2.0/24", "", "", "", "", "signup/email signup_paused", uint32(7)).
			AddRow(at+2, "c", denialsTenant, "push_targets_changed", "", "api_token", "", "streams", "stream-1", "", uint32(1)))
	first, err := server.ListAccountActivity(ctx, &periscopepb.ListAccountActivityRequest{Since: timestamppb.New(since), Until: timestamppb.New(until), Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.GetEvents()) != 2 || first.GetNextCursor() == "" || first.GetSettling() || len(first.GetNotRecorded()) == 0 {
		t.Fatalf("first page = %v", first)
	}
	login, signup := first.GetEvents()[0], first.GetEvents()[1]
	if login.GetCategory() != "sign_in" || login.GetResult() != "refused" || login.GetNetwork() != "192.0.2.0/24" {
		t.Errorf("failed sign-in = %v", login)
	}
	if signup.GetCategory() != "signup" || signup.GetResult() != "refused" || signup.GetTenantId() != "" || signup.GetCount() != 7 {
		t.Errorf("refused sign-up = %v", signup)
	}
	mock.ExpectQuery(`periscope\.api_events`).WillReturnRows(sqlmock.NewRows(activityColumns).
		AddRow(at+2, "c", denialsTenant, "push_targets_changed", "", "api_token", "", "streams", "stream-1", "", uint32(1)))
	second, err := server.ListAccountActivity(ctx, &periscopepb.ListAccountActivityRequest{Cursor: first.GetNextCursor(), Limit: 900})
	if err != nil || len(second.GetEvents()) != 1 || second.GetNextCursor() != "" || !second.GetSince().AsTime().Equal(since) {
		t.Fatalf("second page = %v, %v", second, err)
	}
	if event := second.GetEvents()[0]; event.GetCategory() != "target" || event.GetAction() != "push_target.changed" || event.GetResult() != "ok" {
		t.Errorf("target change = %v", event)
	}
}

func TestActivityFilterSelectsKinds(t *testing.T) {
	for _, tc := range []struct {
		action, result string
		want, without  []string
	}{
		{"", "", []string{"auth_login_failed", "signup_refused", "publish_refused", "tenant.created", "enrollment_token_created"}, nil},
		{"sign_in", "", []string{"auth_login_succeeded", "auth_login_failed"}, []string{"tenant_created"}},
		{"sign_in", "refused", []string{"auth_login_failed"}, []string{"auth_login_succeeded"}},
		{"push_target.changed", "", []string{"push_targets_changed"}, []string{"pull_source_changed", "stream_created"}},
		{"cluster", "ok", []string{"cluster_created"}, []string{"node_enrolled"}},
	} {
		kinds, ok := activityKindsFor(tc.action, tc.result)
		if !ok {
			t.Errorf("%q/%q selects nothing", tc.action, tc.result)
		}
		for _, kind := range tc.want {
			if !slices.Contains(kinds, kind) {
				t.Errorf("%q/%q misses %s", tc.action, tc.result, kind)
			}
		}
		for _, kind := range tc.without {
			if slices.Contains(kinds, kind) {
				t.Errorf("%q/%q includes %s", tc.action, tc.result, kind)
			}
		}
	}
}

// Free text and values of an event stay out of the feed: the query reads only
// these three fields of the stored details.
func TestActivityQueryReadsOnlyNeutralDetails(t *testing.T) {
	for _, part := range strings.Split(accountActivityQuery, "JSONExtract")[1:] {
		allowed := false
		for _, field := range []string{"'ip_bucket'", "'auth_type'", "'changed_fields'"} {
			allowed = allowed || strings.Contains(strings.SplitN(part, ")", 2)[0], field)
		}
		if !allowed {
			t.Errorf("query reads another field: JSONExtract%.60s", part)
		}
	}
}
