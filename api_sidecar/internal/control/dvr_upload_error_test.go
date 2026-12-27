package control

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A failed segment upload is logged and reported; the presigned query is a credential.
func TestUploadSegmentErrorNamesNoPresignedQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()
	segment := filepath.Join(t.TempDir(), "seg.ts")
	if err := os.WriteFile(segment, []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := (&DVRManager{}).uploadSegmentToS3(t.Context(), segment, srv.URL+"/seg.ts?X-Amz-Signature=0123abcd")
	if err == nil || strings.Contains(err.Error(), "X-Amz-Signature") {
		t.Fatalf("err = %v, want a failure without the presigned query", err)
	}
}
