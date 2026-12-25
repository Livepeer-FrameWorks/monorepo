package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeBillingDocumentClient struct {
	listTenant string
	getTenant  string
	getKind    string
	getID      string
}

func (f *fakeBillingDocumentClient) ListBillingDocuments(_ context.Context, tenantID string) (*purserpb.ListBillingDocumentsResponse, error) {
	f.listTenant = tenantID
	return &purserpb.ListBillingDocumentsResponse{Documents: []*purserpb.BillingDocument{{Id: "doc", Kind: "invoice"}}}, nil
}

func (f *fakeBillingDocumentClient) GetBillingDocument(_ context.Context, tenantID, kind, documentID string) (*purserpb.GetBillingDocumentResponse, error) {
	f.getTenant, f.getKind, f.getID = tenantID, kind, documentID
	return &purserpb.GetBillingDocumentResponse{
		Document:    &purserpb.BillingDocument{DownloadFilename: "INV-0001.pdf"},
		ContentType: "application/pdf", Content: []byte("%PDF-1.4 invoice"), Sha256: "abc123",
	}, nil
}

func TestBillingDocumentDownloadIsTenantBoundAttachment(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &fakeBillingDocumentClient{}
	handler := NewBillingDocumentHandlers(fake)
	router := gin.New()
	router.GET("/v1/billing/documents/:kind/:id", func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), ctxkeys.KeyTenantID, "11111111-1111-1111-1111-111111111111")
		c.Request = c.Request.WithContext(ctx)
		handler.Download()(c)
	})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/billing/documents/invoice/22222222-2222-2222-2222-222222222222", nil)
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	if fake.getTenant != "11111111-1111-1111-1111-111111111111" || fake.getKind != "invoice" || fake.getID != "22222222-2222-2222-2222-222222222222" {
		t.Fatalf("unexpected downstream request: %+v", fake)
	}
	if disposition := recorder.Header().Get("Content-Disposition"); disposition != `attachment; filename="INV-0001.pdf"` {
		t.Fatalf("content disposition = %q", disposition)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/pdf" || recorder.Body.String() != "%PDF-1.4 invoice" {
		t.Fatalf("content type = %q body = %q, want the PDF bytes as application/pdf", contentType, recorder.Body.String())
	}
	if recorder.Header().Get("Cache-Control") != "private, no-store" || recorder.Header().Get("X-Document-SHA256") != "abc123" {
		t.Fatalf("missing immutable/private headers: %v", recorder.Header())
	}
}

func TestBillingDocumentDownloadRequiresTenantContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/:kind/:id", NewBillingDocumentHandlers(&fakeBillingDocumentClient{}).Download())
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/invoice/id", nil))
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "tenant context required") {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

type failingBillingDocumentClient struct {
	fakeBillingDocumentClient
	err error
}

func (f *failingBillingDocumentClient) ListBillingDocuments(context.Context, string) (*purserpb.ListBillingDocumentsResponse, error) {
	return nil, f.err
}

func TestBillingDocumentErrorsHideTheServiceBehindThem(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, tc := range map[string]struct {
		err  error
		code int
		body string
	}{
		"unreachable":   {status.Error(codes.Unavailable, "connection error: dial tcp 10.0.0.7:9003: refused"), http.StatusServiceUnavailable, `{"error":"service temporarily unavailable"}`},
		"caller's data": {status.Error(codes.InvalidArgument, "kind must be invoice"), http.StatusBadRequest, `{"error":"kind must be invoice"}`},
	} {
		t.Run(name, func(t *testing.T) {
			router := gin.New()
			router.GET("/", func(c *gin.Context) {
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyTenantID, "11111111-1111-1111-1111-111111111111"))
				NewBillingDocumentHandlers(&failingBillingDocumentClient{err: tc.err}).List()(c)
			})
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
			if recorder.Code != tc.code || recorder.Body.String() != tc.body {
				t.Fatalf("answer = %d %s, want %d %s", recorder.Code, recorder.Body, tc.code, tc.body)
			}
		})
	}
}
