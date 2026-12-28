package control

import (
	"fmt"
	"path/filepath"

	"frameworks/api_sidecar/internal/dvrprotect"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// handleReleaseDVRSegmentHolds releases the holds an operator named (all of the recording's holds when none are
// named). The released files are then deleted or kept by the normal deletion paths.
func handleReleaseDVRSegmentHolds(req *ipcpb.ReleaseDVRSegmentHolds, logger logging.Logger) {
	if req == nil {
		return
	}
	log := logger.WithFields(logging.Fields{
		"dvr_hash":   req.GetDvrHash(),
		"request_id": req.GetRequestId(),
		"reason":     req.GetReason(),
	})
	released, err := ReleaseDVRSegmentHolds(req.GetDvrHash(), req.GetSegmentNames())
	if err != nil {
		log.WithError(err).Warn("Failed to release held DVR segment files")
		return
	}
	log.WithFields(logging.Fields{
		"asked":    len(req.GetSegmentNames()),
		"released": len(released),
	}).Warn("Operator released held DVR segment files; deletion paths may now remove them")
}

// ReleaseDVRSegmentHolds releases holds of the recording dvrHash on this node and returns the released names.
func ReleaseDVRSegmentHolds(dvrHash string, names []string) ([]string, error) {
	if !dvrpolicy.ValidSegmentName(dvrHash) {
		return nil, fmt.Errorf("dvr hash %.200q is not a plain directory name", dvrHash)
	}
	for _, name := range names {
		if !dvrpolicy.ValidSegmentName(name) {
			return nil, fmt.Errorf("segment name %.200q is not a plain file name", name)
		}
	}
	dvrDir := ""
	if job, ok := LookupActiveDVR(dvrHash); ok {
		dvrDir = job.OutputDir
	} else if segmentsDir := resolveDVRSegmentsDirByHash(dvrHash); segmentsDir != "" {
		dvrDir = filepath.Dir(segmentsDir)
	}
	if dvrDir == "" {
		return nil, nil
	}
	return dvrprotect.Release(dvrDir, names)
}
