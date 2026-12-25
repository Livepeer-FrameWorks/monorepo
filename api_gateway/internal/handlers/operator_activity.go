package handlers

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const operatorActivityScope = "activity:read"

type OperatorReadTokenValidator interface {
	ValidateOperatorReadToken(context.Context, *commodorepb.ValidateOperatorReadTokenRequest) (*commodorepb.ValidateOperatorReadTokenResponse, error)
}

type AccountActivityReader interface {
	ListAccountActivity(context.Context, *periscopepb.ListAccountActivityRequest) (*periscopepb.ListAccountActivityResponse, error)
}

var (
	_ OperatorReadTokenValidator = (*commodore.GRPCClient)(nil)
	_ AccountActivityReader      = (*periscope.GRPCClient)(nil)
)

// OperatorActivityHandlers serves the account activity feed to the holder of
// an operator read token. No other Bridge route or service accepts that token.
type OperatorActivityHandlers struct {
	Tokens   OperatorReadTokenValidator
	Activity AccountActivityReader
}

// List answers one page. The token is read from the Authorization header only,
// and the read uses Bridge's own service credentials after the token passed.
func (h OperatorActivityHandlers) List(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if h.Tokens == nil || h.Activity == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Account activity unavailable"})
		return
	}
	ctx := c.Request.Context()
	for _, key := range []ctxkeys.Key{ctxkeys.KeyJWTToken, ctxkeys.KeyTenantID, ctxkeys.KeyUserID} {
		ctx = context.WithValue(ctx, key, "")
	}
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if ok {
		check, err := h.Tokens.ValidateOperatorReadToken(ctx, &commodorepb.ValidateOperatorReadTokenRequest{Token: strings.TrimSpace(token), Scope: operatorActivityScope})
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Account activity unavailable"})
			return
		}
		ok = check.GetValid()
	}
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "A valid operator read token is required"})
		return
	}
	req, problem := operatorActivityRequest(c)
	if problem != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": problem})
		return
	}
	page, err := h.Activity.ListAccountActivity(ctx, req)
	if err != nil {
		_ = c.Error(err) //nolint:errcheck // returns err, recorded for the access log
	}
	switch status.Code(err) {
	case codes.OK:
	case codes.InvalidArgument:
		c.JSON(http.StatusBadRequest, gin.H{"error": status.Convert(err).Message()})
		return
	case codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Account activity unavailable"})
		return
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Account activity unavailable"})
		return
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(page)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Account activity unavailable"})
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}

func operatorActivityRequest(c *gin.Context) (*periscopepb.ListAccountActivityRequest, string) {
	req := &periscopepb.ListAccountActivityRequest{
		Cursor: c.Query("cursor"), TenantId: c.Query("tenant_id"), Action: c.Query("action"), Result: c.Query("result"),
	}
	for name, target := range map[string]**timestamppb.Timestamp{"since": &req.Since, "until": &req.Until} {
		if raw := c.Query(name); raw != "" {
			at, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, name + " must be an RFC 3339 time"
			}
			*target = timestamppb.New(at)
		}
	}
	if raw := c.Query("limit"); raw != "" {
		limit, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || limit < 1 {
			return nil, "limit must be a positive number"
		}
		req.Limit = int32(limit)
	}
	return req, ""
}
