package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// A failed recovery download becomes the job's error; the presigned query is a credential.
func TestFetchToFileErrorNamesNoPresignedQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()
	err := fetchToFile(t.Context(), srv.URL+"/seg.ts?X-Amz-Signature=0123abcd", filepath.Join(t.TempDir(), "seg.ts"))
	if err == nil || strings.Contains(err.Error(), "X-Amz-Signature") {
		t.Fatalf("err = %v, want a failure without the presigned query", err)
	}
}
