package grpc

import (
	"frameworks/api_balancing/internal/control"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// viewerResolveFailureLevel is the log level of a viewer resolution that
// returned an error. A refusal that answers the request is info, a
// destination that is not ready is a warning (under a viewer herd it is one
// line per viewer), and anything else is a fault.
func viewerResolveFailureLevel(err error) logrus.Level {
	switch status.Code(err) {
	case codes.NotFound, codes.FailedPrecondition, codes.PermissionDenied, codes.Unauthenticated, codes.InvalidArgument:
		return logrus.InfoLevel
	}
	if control.ClassifyViewerPlacementError(err) == control.ViewerPlacementNotReady {
		return logrus.WarnLevel
	}
	return logrus.ErrorLevel
}
