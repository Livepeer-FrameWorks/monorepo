package listmonk

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDeleteSubscriber(t *testing.T) {
	const address = "o'neil@example.com"
	for name, tc := range map[string]struct {
		present, stays bool
		status         int
		hang           bool
		want, wantErr  bool
	}{
		"deleted":             {present: true, status: http.StatusOK, want: true},
		"no subscriber":       {},
		"deleted meanwhile":   {present: true, status: http.StatusNotFound, want: true},
		"rate limit":          {present: true, status: http.StatusTooManyRequests, wantErr: true},
		"server error":        {present: true, status: http.StatusInternalServerError, wantErr: true},
		"wrong credentials":   {present: true, status: http.StatusForbidden, wantErr: true},
		"timeout":             {present: true, status: http.StatusOK, hang: true, wantErr: true},
		"it is still present": {present: true, stays: true, status: http.StatusOK, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			present := tc.present
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/subscribers":
					if r.URL.Query().Get("query") != "subscribers.email='o''neil@example.com'" {
						t.Errorf("query = %q", r.URL.Query().Get("query"))
					}
					if !present {
						fmt.Fprint(w, `{"data":{"results":[]}}`)
						return
					}
					fmt.Fprint(w, `{"data":{"results":[{"id":7,"status":"enabled","lists":[]}]}}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/subscribers/7":
					if tc.hang {
						time.Sleep(300 * time.Millisecond)
						return
					}
					w.WriteHeader(tc.status)
					if tc.status == http.StatusOK || tc.status == http.StatusNotFound {
						present = tc.stays
						fmt.Fprint(w, `{"data":true}`)
					}
				default:
					t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
				}
			}))
			defer server.Close()
			client := NewClient(server.URL, "user", "token", WithHTTPExecutor(nil, nil), WithHTTPClient(&http.Client{Timeout: 100 * time.Millisecond}))
			client.httpExecutor = nil
			got, err := client.DeleteSubscriber(t.Context(), address)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("deleted = %v, %v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "neil") {
				t.Fatalf("the failure names the address: %v", err)
			}
			if tc.want {
				if got, err = client.DeleteSubscriber(t.Context(), address); err != nil || got {
					t.Fatalf("repeat = %v, %v", got, err)
				}
			}
		})
	}
}
