package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeReadTokens struct {
	created *commodorepb.AdminCreateOperatorReadTokenRequest
}

func (f *fakeReadTokens) AdminCreateOperatorReadToken(_ context.Context, req *commodorepb.AdminCreateOperatorReadTokenRequest) (*commodorepb.AdminCreateOperatorReadTokenResponse, error) {
	f.created = req
	return &commodorepb.AdminCreateOperatorReadTokenResponse{Value: "fwr_synthetic", Token: &commodorepb.OperatorReadToken{Id: "token-1", Name: req.GetName(), Scope: "activity:read", ExpiresAt: req.GetExpiresAt()}}, nil
}

func (f *fakeReadTokens) AdminListOperatorReadTokens(context.Context, *commodorepb.AdminListOperatorReadTokensRequest) (*commodorepb.AdminListOperatorReadTokensResponse, error) {
	past, future := timestamppb.New(time.Unix(1_700_000_000, 0)), timestamppb.New(time.Now().Add(time.Hour))
	return &commodorepb.AdminListOperatorReadTokensResponse{Tokens: []*commodorepb.OperatorReadToken{
		{Id: "token-1", Prefix: "fwr_aaaa", Name: "live", ExpiresAt: future}, {Id: "token-2", Name: "gone", ExpiresAt: future, RevokedAt: past}, {Id: "token-3", Name: "old", ExpiresAt: past},
	}}, nil
}

func (f *fakeReadTokens) AdminRevokeOperatorReadToken(context.Context, *commodorepb.AdminRevokeOperatorReadTokenRequest) (*commodorepb.AdminRevokeOperatorReadTokenResponse, error) {
	return &commodorepb.AdminRevokeOperatorReadTokenResponse{Changed: true}, nil
}

func TestAdminReadTokens(t *testing.T) {
	f, out := &fakeReadTokens{}, &bytes.Buffer{}
	expires := timestamppb.New(time.Now().Add(time.Hour))
	if err := runReadTokenCreate(t.Context(), out, f, "jwt", &commodorepb.AdminCreateOperatorReadTokenRequest{Name: "watcher", ExpiresAt: expires}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "fwr_synthetic") || !strings.Contains(out.String(), "not be shown again") {
		t.Errorf("create printed %q", out)
	}
	out.Reset()
	if err := runReadTokenList(t.Context(), out, f, "jwt", false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	for i, want := range []string{"STATE", "active", "revoked", "expired"} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d = %q, want %s", i, lines[i], want)
		}
	}
	if err := runReadTokenCreate(t.Context(), out, f, "", nil, false); err == nil {
		t.Error("created a token without an operator session")
	}
}

func TestAdminActivityWithAReadToken(t *testing.T) {
	var got *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if r.Header.Get("Authorization") != "Bearer fwr_synthetic" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"A valid operator read token is required"}`))
			return
		}
		_, _ = w.Write([]byte(`{"events":[{"action":"sign_in","result":"refused","count":1,"added_later":true}],"next_cursor":"next"}`))
	}))
	defer server.Close()
	req, err := accountActivityRequest(activityFlags{since: "2h", limit: 5, action: "sign_in"}, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	if err := runAdminActivityWithToken(t.Context(), out, server.URL, "fwr_synthetic", req, false); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/v1/admin/activity" || got.URL.Query().Get("action") != "sign_in" || got.URL.Query().Get("limit") != "5" || got.URL.Query().Get("since") == "" {
		t.Errorf("request = %s %s", got.Method, got.URL)
	}
	if !strings.Contains(out.String(), "sign_in") || !strings.Contains(out.String(), "--cursor next") || strings.Contains(out.String(), "fwr_") {
		t.Errorf("output = %q", out)
	}
	if err := runAdminActivityWithToken(t.Context(), out, server.URL, "fwr_other", req, false); err == nil || !strings.Contains(err.Error(), "read token is required") {
		t.Errorf("refused token = %v", err)
	}
	for _, address := range []string{"http://bridge.example.com", "http://localhost.example.com"} {
		if err := runAdminActivityWithToken(t.Context(), out, address, "fwr_synthetic", req, false); err == nil || !strings.Contains(err.Error(), "https") {
			t.Errorf("token was sent without TLS to %s: %v", address, err)
		}
	}
}
