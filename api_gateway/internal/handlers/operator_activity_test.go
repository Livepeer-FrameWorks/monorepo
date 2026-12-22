package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeOperatorActivity struct {
	valid    string
	validErr error
	checked  int
	reads    []*periscopepb.ListAccountActivityRequest
	readErr  error
	identity string
}

func (f *fakeOperatorActivity) ValidateOperatorReadToken(_ context.Context, req *commodorepb.ValidateOperatorReadTokenRequest) (*commodorepb.ValidateOperatorReadTokenResponse, error) {
	f.checked++
	return &commodorepb.ValidateOperatorReadTokenResponse{Valid: req.GetToken() == f.valid && req.GetScope() == "activity:read"}, f.validErr
}

func (f *fakeOperatorActivity) ListAccountActivity(ctx context.Context, req *periscopepb.ListAccountActivityRequest) (*periscopepb.ListAccountActivityResponse, error) {
	f.reads = append(f.reads, req)
	f.identity = ctxkeys.GetJWTToken(ctx) + ctxkeys.GetUserID(ctx) + ctxkeys.GetTenantID(ctx)
	return &periscopepb.ListAccountActivityResponse{NextCursor: "next", Events: []*periscopepb.AccountActivity{{Action: "sign_in"}}}, f.readErr
}

func operatorActivityCall(f *fakeOperatorActivity, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/v1/admin/activity", OperatorActivityHandlers{Tokens: f, Activity: f}.List)
	request := httptest.NewRequestWithContext(context.Background(), method, target, nil)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestOperatorActivityNeedsAUsableReadToken(t *testing.T) {
	const token = "fwr_synthetic"
	for name, headers := range map[string]map[string]string{
		"nothing": nil, "another token": {"Authorization": "Bearer fwr_other"}, "session cookie": {"Cookie": "access_token=" + token},
		"API token": {"Authorization": "Bearer fw_synthetic"}, "basic": {"Authorization": "Basic " + token},
	} {
		f := &fakeOperatorActivity{valid: token}
		if response := operatorActivityCall(f, http.MethodGet, "/v1/admin/activity", headers); response.Code != http.StatusUnauthorized || len(f.reads) != 0 {
			t.Errorf("%s: %d, %d reads; want 401 without a read", name, response.Code, len(f.reads))
		}
	}
	f := &fakeOperatorActivity{valid: token, validErr: status.Error(codes.Unavailable, "down")}
	if response := operatorActivityCall(f, http.MethodGet, "/v1/admin/activity", map[string]string{"Authorization": "Bearer " + token}); response.Code != http.StatusServiceUnavailable || len(f.reads) != 0 {
		t.Errorf("unreadable token state: %d; want 503 without a read", response.Code)
	}
}

func TestOperatorActivityReadsWithFilters(t *testing.T) {
	const token = "fwr_synthetic"
	bearer := map[string]string{"Authorization": "Bearer " + token}
	f := &fakeOperatorActivity{valid: token}
	response := operatorActivityCall(f, http.MethodGet,
		"/v1/admin/activity?since=2026-01-02T00:00:00Z&until=2026-01-02T01:00:00Z&limit=5&action=sign_in&result=refused&tenant_id=t", bearer)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"next_cursor"`) || response.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	if got := f.reads[0]; got.GetLimit() != 5 || got.GetAction() != "sign_in" || got.GetResult() != "refused" || got.GetTenantId() != "t" ||
		got.GetUntil().AsTime().Sub(got.GetSince().AsTime()).Hours() != 1 || f.identity != "" {
		t.Fatalf("read %v as %q", got, f.identity)
	}
	for _, query := range []string{"since=yesterday", "limit=many"} {
		if bad := operatorActivityCall(f, http.MethodGet, "/v1/admin/activity?"+query, bearer); bad.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", query, bad.Code)
		}
	}
	f.readErr = status.Error(codes.Internal, "read from internal-host:9000")
	if failed := operatorActivityCall(f, http.MethodGet, "/v1/admin/activity", bearer); failed.Code != http.StatusInternalServerError || strings.Contains(failed.Body.String(), "internal-host") {
		t.Errorf("failure = %d %s", failed.Code, failed.Body)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		f.checked = 0
		if write := operatorActivityCall(f, method, "/v1/admin/activity", bearer); write.Code < 400 || f.checked != 0 {
			t.Errorf("%s = %d after %d token checks; want a refusal", method, write.Code, f.checked)
		}
	}
}
