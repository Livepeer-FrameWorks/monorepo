package triggers

import (
	"context"
	"errors"

	"frameworks/api_balancing/internal/control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// controlPlaneFault reports an error that says Foghorn could not reach or get
// an answer from the control plane, as opposed to an answer about the object.
func controlPlaneFault(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if s, ok := status.FromError(err); ok {
		switch s.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Aborted, codes.ResourceExhausted, codes.Internal, codes.Unknown:
			return true
		}
	}
	return false
}

func playbackUndecided(err error) bool {
	var undecided *control.PlaybackUndecided
	return errors.As(err, &undecided)
}

// undecidedViewer marks a viewer decision that failed on the control plane, so
// the edge may decide it on its saved grant. Any other error is returned as is.
func undecidedViewer(message string, err error) error {
	if !controlPlaneFault(err) {
		return err
	}
	return &control.PlaybackUndecided{Message: message + ": " + err.Error(), Cause: err}
}
