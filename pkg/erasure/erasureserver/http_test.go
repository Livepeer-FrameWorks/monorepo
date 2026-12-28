package erasureserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestHTTPHandlerErasesOnlyForTheServiceToken(t *testing.T) {
	const body = `{"requestId":"` + request + `","tenantId":"` + tenant + `"}`
	for name, tc := range map[string]struct {
		authorization, body string
		want                int
	}{
		"no token":         {"", body, http.StatusUnauthorized},
		"another secret":   {"Bearer prober-secret", body, http.StatusUnauthorized},
		"no bearer scheme": {"service-token", body, http.StatusUnauthorized},
		"no tenant":        {"Bearer service-token", `{"requestId":"` + request + `"}`, http.StatusBadRequest},
		"no JSON":          {"Bearer service-token", "tenant", http.StatusBadRequest},
		"too long":         {"Bearer service-token", strings.Repeat(" ", httpBodyLimit) + body, http.StatusBadRequest},
		"service token":    {"Bearer service-token", body, http.StatusOK},
		"rotated token":    {"Bearer next-token", body, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			// sqlmock refuses every query, so an admitted call must stop at the blocker.
			db, _, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			server := &Server{Confirm: confirmed, Stores: []Store{{Database: "network_observer", Conn: db}}, Blockers: blocked}
			handler := server.HTTPHandler(auth.ServiceTokens{Current: "service-token", Accepted: "next-token"})
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, HTTPPath, strings.NewReader(tc.body))
			if tc.authorization != "" {
				r.Header.Set("Authorization", tc.authorization)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status = %d (%s), want %d", w.Code, w.Body, tc.want)
			}
			if tc.want != http.StatusOK {
				return
			}
			var got erasurepb.EraseTenantDataResponse
			if err = protojson.Unmarshal(w.Body.Bytes(), &got); err != nil || got.GetDone() || got.RowsRemaining != nil || len(got.GetWaitingFor()) != 1 {
				t.Fatalf("answer = %v, %v", &got, err)
			}
		})
	}
}
