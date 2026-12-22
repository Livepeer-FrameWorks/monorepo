package handlers

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type signOutCommodore struct{ *clientstest.FakeCommodore }

func (signOutCommodore) Logout(context.Context, string) (*commodorepb.LogoutResponse, error) {
	return &commodorepb.LogoutResponse{Success: true}, nil
}

// A customer's own edge has a name below the platform domain, so a browser must
// never send it a session cookie, including one an earlier release set.
func TestSessionCookiesNeverReachOtherHostsOfTheDomain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	bridge := &url.URL{Scheme: "https", Host: "bridge.example.net", Path: "/"}
	edge := &url.URL{Scheme: "https", Host: "edge-1.customer.example.net", Path: "/"}
	session := &commodorepb.AuthResponse{
		Token: "new-access", RefreshToken: "new-refresh", User: &commodorepb.User{Id: "u1", TenantId: "new-tenant"},
	}
	fake := signOutCommodore{&clientstest.FakeCommodore{
		LoginFn: func(context.Context, *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
			return session, nil
		},
		RefreshTokenFn: func(_ context.Context, token string) (*commodorepb.AuthResponse, error) {
			if token == "rejected" {
				return nil, status.Error(codes.Unauthenticated, "invalid or expired refresh token")
			}
			return session, nil
		},
	}}
	h := NewAuthHandlers(fake, logging.NewLogger(), AuthConfig{
		CookieDomain: ".example.net",
		Runtime:      func() AuthRuntime { return AuthRuntime{SecureCookies: true} },
	})
	for _, tc := range []struct {
		name, refresh, body string
		handler             gin.HandlerFunc
		signedIn            bool
	}{
		{"login", "old-refresh", `{"email":"a@example.org","password":"secret-password"}`, h.Login(), true},
		{"refresh", "old-refresh", `{}`, h.RefreshToken(), true},
		{"rejected refresh", "rejected", `{}`, h.RefreshToken(), false},
		{"logout", "old-refresh", `{}`, h.Logout(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			jar.SetCookies(bridge, []*http.Cookie{
				{Name: accessTokenCookie, Value: "old-access", Path: "/", Domain: "example.net", Secure: true},
				{Name: refreshTokenCookie, Value: tc.refresh, Path: "/", Domain: "example.net", Secure: true},
				{Name: tenantIDCookie, Value: "old-tenant", Path: "/", Domain: "example.net", Secure: true},
			})
			if len(jar.Cookies(edge)) != 3 {
				t.Fatal("the old cookies do not cover the edge, so this test proves nothing")
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(context.Background(), http.MethodPost, bridge.String(), strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			for _, cookie := range jar.Cookies(bridge) {
				c.Request.AddCookie(cookie)
			}
			tc.handler(c)
			jar.SetCookies(bridge, rec.Result().Cookies())

			if sent := jar.Cookies(edge); len(sent) != 0 {
				t.Errorf("a customer's edge receives session cookies: %v (status %d)", sent, rec.Code)
			}
			got := map[string]string{}
			for _, cookie := range jar.Cookies(bridge) {
				if _, twice := got[cookie.Name]; twice {
					t.Errorf("%s is sent twice", cookie.Name)
				}
				got[cookie.Name] = cookie.Value
			}
			want := map[string]string{}
			if tc.signedIn {
				want = map[string]string{accessTokenCookie: "new-access", refreshTokenCookie: "new-refresh", tenantIDCookie: "new-tenant"}
			}
			if len(got) != len(want) {
				t.Errorf("Bridge receives %v, want %v", got, want)
			}
			for name, value := range want {
				if got[name] != value {
					t.Errorf("Bridge receives %s=%q, want %q", name, got[name], value)
				}
			}
		})
	}
}
