package handlers

import (
	"context"
	"io"
	"net/http"
	"time"

	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/lookout"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	authentication "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type PlatformIssueHandlers struct {
	Lookout lookout.PlatformIssueClient
}

func (h PlatformIssueHandlers) PublicFeed(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.Lookout == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Incident updates unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, ctxkeys.KeyJWTToken, "")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "")
	data, err := h.Lookout.ReadPublishedPlatformIssues(ctx, &pb.ReadPublishedPlatformIssuesRequest{})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Incident updates unavailable"})
		return
	}
	c.Header("Cache-Control", "public, max-age=15, s-maxage=15, stale-if-error=300")
	writePlatformIssueJSON(c, data)
}

func (h PlatformIssueHandlers) List(c *gin.Context) {
	if h.allowOperator(c) {
		data, err := h.Lookout.ListPlatformIssues(c.Request.Context(), &pb.ListPlatformIssuesRequest{BeforeId: c.Query("before")})
		writePlatformIssueResult(c, data, err)
	}
}

func (h PlatformIssueHandlers) Save(c *gin.Context) {
	var req pb.SavePlatformIssueRequest
	if h.allowOperator(c) && readPlatformIssueJSON(c, &req) {
		data, err := h.Lookout.SavePlatformIssue(c.Request.Context(), &req)
		writePlatformIssueResult(c, data, err)
	}
}

func (h PlatformIssueHandlers) Act(c *gin.Context) {
	var req pb.ActOnPlatformIssueRequest
	if h.allowOperator(c) && readPlatformIssueJSON(c, &req) {
		data, err := h.Lookout.ActOnPlatformIssue(c.Request.Context(), &req)
		writePlatformIssueResult(c, data, err)
	}
}

func (h PlatformIssueHandlers) allowOperator(c *gin.Context) bool {
	c.Header("Cache-Control", "private, no-store")
	if err := authentication.RequirePlatformOperatorJWT(c.Request.Context()); err != nil || middleware.IsDemoMode(c.Request.Context()) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Platform operator session required"})
		return false
	}
	if h.Lookout == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Platform issues unavailable"})
		return false
	}
	return true
}

func readPlatformIssueJSON(c *gin.Context, message proto.Message) bool {
	if c.ContentType() != "application/json" {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "Send an application/json body"})
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10))
	if err != nil || protojson.Unmarshal(raw, message) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid platform issue request"})
		return false
	}
	return true
}

func writePlatformIssueResult(c *gin.Context, data proto.Message, err error) {
	if err == nil {
		writePlatformIssueJSON(c, data)
		return
	}
	var code int
	switch status.Code(err) {
	case codes.InvalidArgument:
		code = http.StatusBadRequest
	case codes.PermissionDenied, codes.Unauthenticated:
		code = http.StatusForbidden
	case codes.NotFound:
		code = http.StatusNotFound
	case codes.FailedPrecondition, codes.Aborted, codes.AlreadyExists:
		code = http.StatusConflict
	case codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented:
		code = http.StatusServiceUnavailable
	default:
		code = http.StatusInternalServerError
	}
	_ = c.Error(err) //nolint:errcheck // returns err, recorded for the access log
	message := "Platform issues unavailable"
	if code < 500 {
		message = status.Convert(err).Message()
	}
	c.JSON(code, gin.H{"error": message})
}

func writePlatformIssueJSON(c *gin.Context, message proto.Message) {
	raw, err := protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(message)
	if err != nil {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Platform issues unavailable"})
		return
	}
	c.Data(http.StatusOK, "application/json", raw)
}
