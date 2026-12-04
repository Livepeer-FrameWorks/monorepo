package grpc

import (
	"errors"
	"testing"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A refusal that answers the request, such as a stream that is offline or a
// viewer who may not watch, is not a fault of this service.
func TestViewerResolveFailureLevel(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want logrus.Level
	}{
		"offline stream":   {status.Error(codes.FailedPrecondition, "stream is offline"), logrus.InfoLevel},
		"no artifact":      {status.Error(codes.NotFound, "not found"), logrus.InfoLevel},
		"viewer refused":   {status.Error(codes.PermissionDenied, "denied"), logrus.InfoLevel},
		"bad request":      {status.Error(codes.InvalidArgument, "bad"), logrus.InfoLevel},
		"cell not ready":   {status.Error(codes.Unavailable, "not ready"), logrus.WarnLevel},
		"internal failure": {status.Error(codes.Internal, "db"), logrus.ErrorLevel},
		"unclassified":     {errors.New("unexpected"), logrus.ErrorLevel},
	} {
		t.Run(name, func(t *testing.T) {
			if got := viewerResolveFailureLevel(tc.err); got != tc.want {
				t.Errorf("level = %s, want %s", got, tc.want)
			}
		})
	}
}
