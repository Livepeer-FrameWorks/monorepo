package erasureserver

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
)

// HTTPPath is where a service without a gRPC listener serves EraseTenantData.
const HTTPPath = "/v1/tenant-erasure"

const (
	httpBodyLimit = 4 << 10
	// httpEraseTime replaces the listener's write timeout, which is shorter
	// than one bounded erasure.
	httpEraseTime = 2 * time.Minute
)

// HTTPHandler serves EraseTenantData as JSON for callers with the service token.
func (s *Server) HTTPHandler(tokens auth.ServiceTokens) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !bearer || !tokens.Matches(token) {
			http.Error(w, "service token required", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpBodyLimit))
		if err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var req erasurepb.EraseTenantDataRequest
		if err = protojson.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		tenant, tenantErr := uuid.Parse(req.GetTenantId())
		request, requestErr := uuid.Parse(req.GetRequestId())
		if tenantErr != nil || requestErr != nil {
			http.Error(w, "tenant_id and request_id must be UUIDs", http.StatusBadRequest)
			return
		}
		// A writer without deadlines needs no longer one.
		if err = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(httpEraseTime)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			http.Error(w, "extend the write deadline", http.StatusInternalServerError)
			return
		}
		result, err := s.Erase(r.Context(), erasure.Request{ID: request.String(), TenantID: tenant.String()})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		answer, err := protojson.Marshal(result)
		if err != nil {
			http.Error(w, "encode the result", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err = w.Write(answer); err != nil {
			// The caller is gone; it repeats the call and gets the same answer.
			return
		}
	})
}
