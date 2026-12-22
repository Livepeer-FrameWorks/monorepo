package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func cookieRequest(header string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "https://bridge.example.net/auth/refresh", nil)
	if header != "" {
		r.Header.Set("Cookie", header)
	}
	return r
}

func TestReadSessionCookies(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		want         SessionCookies
	}{
		{"none", "", SessionCookies{}},
		{"unrelated", "a=b", SessionCookies{}},
		{"v0.3.23 session", "access_token=A; refresh_token=R", SessionCookies{Access: "A", Refresh: "R"}},
		{"v0.3.23 session, access expired", "refresh_token=R", SessionCookies{Refresh: "R"}},
		{"same value under two scopes", "refresh_token=R; access_token=A; access_token=A; refresh_token=R", SessionCookies{Access: "A", Refresh: "R"}},
		{"escaped value", "refresh_token=a%2Bb", SessionCookies{Refresh: "a+b"}},
		{"empty planted value", "refresh_token=; access_token=; refresh_token=R; access_token=A", SessionCookies{Access: "A", Refresh: "R"}},
		{"both names", "access_token=A; __Host-access_token=A; refresh_token=R; __Host-refresh_token=R", SessionCookies{Access: "A", Refresh: "R"}},
		{"only __Host- names", "__Host-access_token=A; __Host-refresh_token=R", SessionCookies{Access: "A", Refresh: "R"}},
		{"planted before the genuine cookies", "refresh_token=X; access_token=Y; access_token=A; __Host-access_token=A; refresh_token=R; __Host-refresh_token=R", SessionCookies{Access: "A", Refresh: "R"}},
		{"planted access while the genuine one is expired", "access_token=Y; refresh_token=R; __Host-refresh_token=R", SessionCookies{Refresh: "R"}},
		{"v0.3.23 replica rotated last", "access_token=A2; __Host-access_token=A; refresh_token=R2; __Host-refresh_token=R", SessionCookies{Access: "A2", Refresh: "R2"}},
		{"planted, v0.3.23 replica rotated last", "refresh_token=X; access_token=A2; refresh_token=R2; __Host-refresh_token=R", SessionCookies{Conflict: true}},
		{"planted on a v0.3.23 session", "refresh_token=X; access_token=A; refresh_token=R", SessionCookies{Conflict: true}},
		{"planted access on a v0.3.23 session", "access_token=Y; access_token=A; refresh_token=R", SessionCookies{Refresh: "R"}},
		{"look-alike names", "__host-refresh_token=X; \u2000__Host-refresh_token=X; =__Host-refresh_token=X; refresh_token=R", SessionCookies{Refresh: "R"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReadSessionCookies(cookieRequest(tc.header)); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	if got := ReadSessionCookies(nil); got != (SessionCookies{}) {
		t.Fatalf("nil request: %+v", got)
	}
}

func BenchmarkSessionCookies(b *testing.B) {
	jwt := strings.Repeat("j", 420)
	plain := "access_token=" + jwt + "; refresh_token=" + strings.Repeat("r", 40) + "; tenant_id=t"
	both := plain + "; __Host-access_token=" + jwt + "; __Host-refresh_token=" + strings.Repeat("r", 40)
	b.Run("before/r.Cookie", func(b *testing.B) {
		r := cookieRequest(plain)
		b.ReportAllocs()
		for b.Loop() {
			_, _ = r.Cookie(AccessTokenCookie)
		}
	})
	b.Run("after/plain", func(b *testing.B) {
		r := cookieRequest(plain)
		b.ReportAllocs()
		for b.Loop() {
			_ = ReadSessionCookies(r)
		}
	})
	b.Run("after/both", func(b *testing.B) {
		r := cookieRequest(both)
		b.ReportAllocs()
		for b.Loop() {
			_ = ReadSessionCookies(r)
		}
	})
	b.Run("after/no cookies", func(b *testing.B) {
		r := cookieRequest("")
		b.ReportAllocs()
		for b.Loop() {
			_ = ReadSessionCookies(r)
		}
	})
}
