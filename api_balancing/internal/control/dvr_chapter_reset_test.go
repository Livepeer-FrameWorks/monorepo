package control

import (
	"slices"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// `frameworks cluster diagnose dvr --reset-failed-chapters` calls the reset with an operator
// session, so the service-token interceptor must let a JWT reach the handler,
// which admits only platform operators.
func TestFailedChapterResetAcceptsAJWT(t *testing.T) {
	if !slices.Contains(jwtCapableMethods(), foghornpb.DVRControlService_ResetFailedDVRChapters_FullMethodName) {
		t.Fatalf("%s is service-token only; operator sessions cannot reach it", foghornpb.DVRControlService_ResetFailedDVRChapters_FullMethodName)
	}
}
