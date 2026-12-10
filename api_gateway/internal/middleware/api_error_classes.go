package middleware

import (
	"errors"
	"net/http"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// APIErrorClasses counts a request's errors by public error class. A run of
// NotFound or Forbidden answers to one tenant's calls is how ID enumeration
// shows in api_requests.
type APIErrorClasses struct {
	NotFound        uint32
	Forbidden       uint32
	InvalidArgument uint32
	Unauthenticated uint32
}

func (c *APIErrorClasses) add(o APIErrorClasses) {
	c.NotFound += o.NotFound
	c.Forbidden += o.Forbidden
	c.InvalidArgument += o.InvalidArgument
	c.Unauthenticated += o.Unauthenticated
}

// GRPCErrorClasses classifies one error returned without a GraphQL response,
// such as an MCP tool call's, by its gRPC status or the gateway's own
// refusal sentinels.
func GRPCErrorClasses(err error) APIErrorClasses {
	switch {
	case err == nil:
		return APIErrorClasses{}
	case errors.Is(err, ErrNotFound):
		return APIErrorClasses{NotFound: 1}
	case errors.Is(err, ErrForbidden):
		return APIErrorClasses{Forbidden: 1}
	case errors.Is(err, ErrInvalidInput):
		return APIErrorClasses{InvalidArgument: 1}
	case errors.Is(err, auth.ErrUnauthenticated):
		return APIErrorClasses{Unauthenticated: 1}
	}
	st, ok := status.FromError(err)
	if !ok {
		return APIErrorClasses{}
	}
	switch st.Code() {
	case codes.NotFound:
		return APIErrorClasses{NotFound: 1}
	case codes.PermissionDenied:
		return APIErrorClasses{Forbidden: 1}
	case codes.InvalidArgument, codes.OutOfRange:
		return APIErrorClasses{InvalidArgument: 1}
	case codes.Unauthenticated:
		return APIErrorClasses{Unauthenticated: 1}
	}
	return APIErrorClasses{}
}

// HTTPErrorClasses classifies a request that returned no GraphQL response by
// its HTTP status.
func HTTPErrorClasses(status int) APIErrorClasses {
	switch status {
	case http.StatusNotFound:
		return APIErrorClasses{NotFound: 1}
	case http.StatusForbidden:
		return APIErrorClasses{Forbidden: 1}
	case http.StatusBadRequest:
		return APIErrorClasses{InvalidArgument: 1}
	case http.StatusUnauthorized:
		return APIErrorClasses{Unauthenticated: 1}
	}
	return APIErrorClasses{}
}
