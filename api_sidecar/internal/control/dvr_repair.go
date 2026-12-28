package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Operator segment-ledger repair on the node that wrote a recording. Foghorn
// asks for the recording's segment files (DVRRepairListRequest), then orders
// the upload of the ones its ledger lacks (DVRRepairUploadOrder). Neither
// changes local state: no file is recorded, marked synced or deleted, so the
// local cleanup keeps treating the files as it did before the repair.

// dvrRepairUploadTimeout bounds one file's repair upload.
const dvrRepairUploadTimeout = 5 * time.Minute

// dvrRepairSegmentsDir is where the node keeps the recording's segments.
var dvrRepairSegmentsDir = func(dvrHash string) (string, bool) {
	if job, ok := LookupActiveDVR(dvrHash); ok && job != nil && job.OutputDir != "" {
		return filepath.Join(job.OutputDir, "segments"), true
	}
	dir, scanOK := resolveDVRSegmentsDirByHashChecked(dvrHash)
	return dir, scanOK && dir != ""
}

// listDVRRepairFiles lists the segment files of a recording: regular files
// with a valid segment name.
func listDVRRepairFiles(dvrHash string) ([]*ipcpb.DVRRepairFile, error) {
	if !dvrpolicy.ValidSegmentName(dvrHash) {
		return nil, errors.New("invalid recording hash")
	}
	dir, ok := dvrRepairSegmentsDir(dvrHash)
	if !ok {
		return nil, errors.New("this node holds no segments directory for the recording")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []*ipcpb.DVRRepairFile
	for _, e := range entries {
		if !e.Type().IsRegular() || !dvrpolicy.ValidSegmentName(e.Name()) {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil || info.Size() <= 0 {
			continue
		}
		files = append(files, &ipcpb.DVRRepairFile{SegmentName: e.Name(), SizeBytes: info.Size()})
	}
	return files, nil
}

func handleDVRRepairListRequest(req *ipcpb.DVRRepairListRequest, logger logging.Logger) {
	reply := &ipcpb.DVRRepairFiles{RequestId: req.GetRequestId(), DvrHash: req.GetDvrHash()}
	files, err := listDVRRepairFiles(req.GetDvrHash())
	if err != nil {
		reply.Error = err.Error()
	}
	reply.Files = files
	if sendErr := sendControlMessage(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrRepairFiles{DvrRepairFiles: reply}}); sendErr != nil {
		logger.WithError(sendErr).WithField("dvr_hash", req.GetDvrHash()).Warn("Failed to send DVR repair file listing")
	}
}

// handleDVRRepairUploadOrder uploads each ordered file of the recording to its
// presigned URL and reports every outcome.
func handleDVRRepairUploadOrder(order *ipcpb.DVRRepairUploadOrder, logger logging.Logger) {
	result := &ipcpb.DVRRepairUploadResult{RequestId: order.GetRequestId(), DvrHash: order.GetDvrHash()}
	dir, ok := dvrRepairSegmentsDir(order.GetDvrHash())
	dm := GetDVRManager()
	for _, upload := range order.GetUploads() {
		outcome := &ipcpb.DVRRepairUploadOutcome{SegmentName: upload.GetSegmentName()}
		result.Outcomes = append(result.Outcomes, outcome)
		name := upload.GetSegmentName()
		if !ok || dm == nil || !dvrpolicy.ValidSegmentName(name) {
			outcome.Error = "this node holds no such segment file"
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			outcome.Error = "this node holds no such segment file"
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), dvrRepairUploadTimeout)
		err = dm.UploadSegmentForRetry(ctx, path, upload.GetPresignedPutUrl())
		cancel()
		if err != nil {
			outcome.Error = err.Error()
			continue
		}
		outcome.SizeBytes = info.Size()
	}
	if err := sendControlMessage(&ipcpb.ControlMessage{SentAt: timestamppb.Now(), Payload: &ipcpb.ControlMessage_DvrRepairUploadResult{DvrRepairUploadResult: result}}); err != nil {
		logger.WithError(err).WithField("dvr_hash", order.GetDvrHash()).Warn("Failed to send DVR repair upload result")
	}
}
