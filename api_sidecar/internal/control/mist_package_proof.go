package control

import (
	"context"
	"time"

	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var (
	// applyUpdateComponent and proveInstalledMist are replaced in tests.
	applyUpdateComponent = updater.Apply
	proveInstalledMist   = updater.ProveInstalledMist
)

// mistProofTimeout bounds one check, including its wait for an install that
// holds the install directory's lock.
var mistProofTimeout = 5 * time.Minute

// checkInstalledMist checks the installed MistServer against its package file
// list for requestID. The newest check is what every node report carries.
func checkInstalledMist(requestID string) *ipcpb.MistPackageProof {
	ctx, cancel := context.WithTimeout(context.Background(), mistProofTimeout)
	defer cancel()
	return proveInstalledMist(ctx, requestID)
}

// handleMistPackageProofRequest answers Foghorn's request with a new check;
// the next node report carries it with the request's ID.
func handleMistPackageProofRequest(logger logging.Logger, requestID string) {
	go func() {
		proof := checkInstalledMist(requestID)
		logWithoutWaiting(logger, func() {
			logger.WithFields(logging.Fields{
				"request_id": requestID, "state": proof.GetState(), "version": proof.GetVersion(),
				"files_checked": proof.GetFilesChecked(), "files_failed": proof.GetFilesFailed(), "failures": proof.GetFailures(),
			}).Info("Checked the installed MistServer against its package file list at Foghorn's request")
		})
	}()
}
