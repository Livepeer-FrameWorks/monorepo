package handlers

import (
	"net/http"
	"testing"
	"time"

	"frameworks/api_assets/internal/withheld"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/assetview"
)

// The thumbnails of a blocked stream or a suspended tenant answer 404 to the
// public and are served, uncached, to an operator holding a valid grant.
func TestWithheldAssetIsRefusedPubliclyAndServedToOperators(t *testing.T) {
	s3 := &fakeS3{data: []byte("jpeg")}
	h, _, _, _ := newTestHandler(s3, "")
	h.serviceTokenAccepted = "next-token"
	set := withheld.New(nil, nil)
	set.Store([]string{"blocked-stream"})
	h.SetWithheld(set)

	public := serveRequest(h, "/assets/blocked-stream/poster.jpg")
	if public.Code != http.StatusNotFound || public.Header().Get("Cache-Control") != "no-store" || s3.calls != 0 {
		t.Fatalf("public request = %d cache=%q s3 calls=%d, want an uncached 404 without a store read", public.Code, public.Header().Get("Cache-Control"), s3.calls)
	}

	for _, token := range []string{"test-token", "next-token"} {
		grant := assetview.Sign(token, "blocked-stream", time.Now().Add(assetview.TTL))
		operator := serveRequest(h, "/assets/blocked-stream/sprite.jpg?"+assetview.QueryParam+"="+grant)
		if operator.Code != http.StatusOK || operator.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("operator request under %s = %d cache=%q, want 200 private, no-store", token, operator.Code, operator.Header().Get("Cache-Control"))
		}
	}

	otherGrant := assetview.Sign("test-token", "other-stream", time.Now().Add(assetview.TTL))
	if w := serveRequest(h, "/assets/blocked-stream/poster.jpg?"+assetview.QueryParam+"="+otherGrant); w.Code != http.StatusNotFound {
		t.Fatalf("grant for another asset = %d, want 404", w.Code)
	}
	expired := assetview.Sign("test-token", "blocked-stream", time.Now().Add(-time.Second))
	if w := serveRequest(h, "/assets/blocked-stream/poster.jpg?"+assetview.QueryParam+"="+expired); w.Code != http.StatusNotFound {
		t.Fatalf("expired grant = %d, want 404", w.Code)
	}

	if w := serveRequest(h, "/assets/open-stream/poster.jpg"); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=30" {
		t.Fatalf("unrelated asset = %d cache=%q, want the public policy", w.Code, w.Header().Get("Cache-Control"))
	}
}
