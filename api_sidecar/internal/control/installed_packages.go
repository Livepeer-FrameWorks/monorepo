package control

import (
	"context"
	"time"

	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// installRecordTimeout bounds the wait for an install that holds the install
// directory's lock.
const installRecordTimeout = 5 * time.Minute

// handleInstalledPackages completes the install records of the packages this
// node runs. It installs, restarts and reloads nothing.
func handleInstalledPackages(logger logging.Logger, packages *ipcpb.InstalledPackages) {
	ctx, cancel := context.WithTimeout(context.Background(), installRecordTimeout)
	defer cancel()
	for _, component := range packages.GetComponents() {
		written, err := updater.CompleteInstallRecord(ctx, component)
		if err == nil && !written {
			continue
		}
		logWithoutWaiting(logger, func() {
			entry := logger.WithFields(logging.Fields{"component": component.GetComponent(), "version": component.GetVersion()})
			if err != nil {
				entry.WithError(err).Warn("Could not complete the install record")
				return
			}
			entry.Info("Completed the install record")
		})
	}
}
