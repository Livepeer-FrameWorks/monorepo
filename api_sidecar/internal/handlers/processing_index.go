package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"frameworks/api_sidecar/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var (
	indexJobPollInterval = 2 * time.Second
	// indexJobBootInterval is the gap between requests that start the stream and read its progress.
	indexJobBootInterval = processingBootRetryInterval
	// A rebuild reads the whole media, which can take any time; it ends when it stops making progress.
	// Mist reports progress in whole steps of 1/255 of the media, so a large asset moves slowly.
	indexJobStallWindow = 15 * time.Minute
	// indexStreamStatus is the status Mist's API lists for an active stream, or "" when it is not active.
	indexStreamStatus = mistActiveStreamStatus
)

// dropPreviousVersion removes this node's copies of a VOD whose size is not
// the stored media's.
var dropPreviousVersion = func(hash string, size uint64) error {
	h := Current()
	if h == nil {
		return errors.New("handlers not initialized")
	}
	_, _, err := h.DropReplacedVOD(hash, size)
	return err
}

// mistStreamOnline is the active_streams status of a stream whose input is ready and serving.
const mistStreamOnline = "Online"

// mistActiveStreamStatus reads one stream's status from Mist's API, which does not keep the stream online.
func mistActiveStreamStatus(ctx context.Context, stream string) (string, error) {
	response, err := mist.NewClient(logger, appconfig.MistClient()).GetActiveStreamsFilteredContext(ctx, []string{stream})
	if err != nil {
		return "", err
	}
	raw, ok := response["active_streams"]
	if !ok {
		return "", errors.New("active_streams missing from Mist's answer")
	}
	// Mist answers null when the stream is not active.
	streams, ok := raw.(map[string]any)
	if !ok {
		return "", nil
	}
	info, ok := streams[stream].(map[string]any)
	if !ok {
		return "", nil
	}
	if status, ok := info["status"].(string); ok {
		return status, nil
	}
	return "", nil
}

// handleIndex makes this node's MistServer rebuild the index of a published clip or VOD, whose media may
// only be in storage. Starting the asset's stream is enough: Mist rejects an outdated index, builds a new
// one and stores it through the relay, which replaces the local index only once the new one is complete.
// The asset's media is only read. Foghorn then has this node upload the index.
func (h *ProcessingJobHandler) handleIndex(req *ipcpb.ProcessingJobRequest, send func(*ipcpb.ControlMessage)) {
	log := h.logger.WithFields(logging.Fields{
		"job_id":        req.GetJobId(),
		"job_type":      req.GetJobType(),
		"artifact_hash": req.GetArtifactHash(),
	})
	reservation := "index+" + req.GetArtifactHash()
	_, existingJobID, claimed := claimPendingJob(reservation, req.GetJobId())
	if !claimed {
		log.WithField("active_job_id", existingJobID).Warn("Index: previous attempt still active, ignoring duplicate dispatch")
		return
	}
	defer releasePendingJob(reservation, req.GetJobId())
	reporter := newProcessingReporter(send, req.GetJobId())
	send = reporter.Send
	stopLease := reporter.StartLease(time.Minute)
	defer stopLease()

	fail := func(format string, args ...any) {
		message := fmt.Sprintf(format, args...)
		log.WithField("reason", message).Warn("Index: job failed")
		h.sendResult(send, req.GetJobId(), "failed", message, nil, "", 0)
	}
	params := req.GetParams()
	assetType, format := params[mist.IndexJobAssetTypeParam], params[mist.IndexJobFormatParam]
	required, err := strconv.ParseInt(params[mist.IndexJobVersionParam], 10, 64)
	stream := strings.TrimSpace(req.GetOutputRuntimeName())
	if err != nil || required < 1 || (assetType != "vod" && assetType != "clip") || format == "" || stream == "" {
		fail("index job has an invalid asset type, format, version or stream")
		return
	}
	rule, ok := mediaIndexRule("media." + format)
	if !ok || rule.Version < required {
		fail("this node's MistServer does not write index version %d for %s", required, format)
		return
	}

	var mediaSize int64
	if raw := params[mist.IndexJobMediaSizeParam]; raw != "" {
		if mediaSize, err = strconv.ParseInt(raw, 10, 64); err != nil || mediaSize < 1 {
			fail("index job has an invalid media size")
			return
		}
	}
	mediaKey := params[mist.IndexJobMediaKeyParam]
	if assetType == "vod" && mediaSize > 0 {
		// A copy of another size is a previous version, which MistServer would
		// index in place of the stored media.
		if err := dropPreviousVersion(req.GetArtifactHash(), uint64(mediaSize)); err != nil {
			fail("could not drop the previous version this node holds: %v", err)
			return
		}
	}

	if params[mist.IndexJobForceParam] == "true" {
		// Foghorn no longer names the stored index of this asset. The node's
		// copy is the one being replaced, and so is a resolution the relay
		// still holds, so Mist reads the media and writes a new index.
		forgetRelayResolutions(assetType, req.GetArtifactHash())
		if err := removeLocalIndexes(h.storagePath, assetType, req.GetArtifactHash(), format); err != nil {
			fail("could not remove the index being replaced: %v", err)
			return
		}
		log.Info("Index job: removed the node's copy of the index being replaced")
		// A running input keeps the index it loaded and serves its metadata.
		if err := stopMistStream(stream); err != nil {
			fail("could not stop the stream that holds the index being replaced: %v", err)
			return
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if ms := req.GetDeadlineUnixMs(); ms > 0 {
		ctx, cancel = context.WithDeadline(ctx, time.UnixMilli(ms))
		defer cancel()
	}
	log.WithField("required_version", required).Info("Index job received")
	var lastBoot time.Time
	lastPercent, progressAt := int64(-1), time.Now()
	for {
		if mediaPath, version := newestLocalIndex(h.storagePath, assetType, req.GetArtifactHash(), format); version >= required {
			// The index describes what MistServer read: refuse one of other media
			// than the stored media the job names.
			if reason := indexedMediaMismatch(mediaPath, mediaKey, uint64(max(mediaSize, 0))); reason != "" {
				fail("the index was built from other media than the stored media: %s", reason)
				return
			}
			log.WithFields(logging.Fields{"media_path": mediaPath, "index_version": version}).Info("Index job completed")
			outputs := map[string]string{
				mist.IndexJobVersionParam: strconv.FormatInt(version, 10),
				mist.IndexJobPathResult:   mediaPath,
			}
			if mediaKey != "" {
				outputs[mist.IndexJobMediaKeyParam] = mediaKey
			}
			if size := indexedMediaSize(mediaPath, mediaSize); size > 0 {
				outputs[mist.IndexJobMediaSizeParam] = strconv.FormatInt(size, 10)
			}
			if spans, spanErr := dtsh.TrackSpansFile(mediaPath + ".dtsh"); spanErr == nil {
				if end := dtsh.EndMs(spans); end > 0 {
					outputs[mist.IndexJobIndexDurationResult] = strconv.FormatInt(end, 10)
				}
			}
			h.sendResult(send, req.GetJobId(), "completed", "", outputs, "", 0)
			return
		}
		if lastBoot.IsZero() || time.Since(lastBoot) >= indexJobBootInterval {
			lastBoot = time.Now()
			if percent, booting := h.indexBootPercent(ctx, stream); booting && percent != lastPercent {
				lastPercent, progressAt = percent, time.Now()
				h.sendProgress(send, req.GetJobId(), int32(min(percent, 99)), 0, 0)
			}
		}
		if time.Since(progressAt) >= indexJobStallWindow {
			fail("the index rebuild made no progress for %s", indexJobStallWindow)
			return
		}
		select {
		case <-ctx.Done():
			fail("the index was not rebuilt before the job's deadline")
			return
		case <-time.After(indexJobPollInterval):
		}
	}
}

// indexedMediaSize is the size of the media an index next to mediaPath was
// built from: the local media file's when the node holds one, which MistServer
// reads first, else the stored media's, which it read through the relay, or 0
// when neither is known.
func indexedMediaSize(mediaPath string, storedSize int64) int64 {
	if info, err := os.Stat(mediaPath); err == nil && info.Mode().IsRegular() {
		return info.Size()
	}
	return max(storedSize, 0)
}

// newestLocalIndex returns the media path and version of the newest local index of the asset, or -1. A
// clip's index is either in the flat directory or in the one of its source stream.
func newestLocalIndex(storagePath, assetType, hash, format string) (mediaPath string, version int64) {
	version = -1
	for _, candidate := range localIndexMediaPaths(storagePath, assetType, hash, format) {
		if _, err := os.Stat(candidate + ".dtsh"); err != nil {
			continue
		}
		if found := localIndexVersion(candidate + ".dtsh"); found != nil && *found > version {
			mediaPath, version = candidate, *found
		}
	}
	return mediaPath, version
}

// localIndexMediaPaths lists the media paths whose index may hold the asset's local index.
func localIndexMediaPaths(storagePath, assetType, hash, format string) []string {
	file := hash + "." + format
	if assetType != "clip" {
		return []string{filepath.Join(storagePath, "vod", file)}
	}
	candidates := []string{filepath.Join(storagePath, "clips", file)}
	streams, err := os.ReadDir(filepath.Join(storagePath, "clips"))
	if err == nil {
		for _, stream := range streams {
			if stream.IsDir() {
				candidates = append(candidates, filepath.Join(storagePath, "clips", stream.Name(), file))
			}
		}
	}
	return candidates
}

// removeLocalIndexes removes every local index of the asset.
func removeLocalIndexes(storagePath, assetType, hash, format string) error {
	for _, candidate := range localIndexMediaPaths(storagePath, assetType, hash, format) {
		if err := os.Remove(candidate + ".dtsh"); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// relayResolutionForgetter drops the relay's cached resolutions of an asset; nil without a relay.
var relayResolutionForgetter atomic.Pointer[func(kind, hash string)]

// SetRelayResolutionForgetter registers how the relay drops its cached resolutions of an asset.
func SetRelayResolutionForgetter(forget func(kind, hash string)) {
	relayResolutionForgetter.Store(&forget)
}

func forgetRelayResolutions(kind, hash string) {
	if forget := relayResolutionForgetter.Load(); forget != nil && *forget != nil {
		(*forget)(kind, hash)
	}
}

// indexBootPercent starts the stream unless it runs, and returns how far its input has read the media.
// booting is false when the input does not report progress: it is not starting, or is already serving.
// A serving input keeps the index it loaded and writes none, and Mist keeps a ready stream online for
// as long as its status is requested, so an online stream is left to close until nobody watches it.
func (h *ProcessingJobHandler) indexBootPercent(ctx context.Context, stream string) (percent int64, booting bool) {
	ctx, cancel := context.WithTimeout(ctx, processingBootRequestTimeout)
	defer cancel()
	if status, err := indexStreamStatus(ctx, stream); err != nil || status == mistStreamOnline {
		return 0, false
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, mistJSONURL(h.mistServerURL, stream, ""), nil)
	if err != nil {
		return 0, false
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	var status struct {
		Percent *float64 `json:"perc"`
	}
	if json.NewDecoder(resp.Body).Decode(&status) != nil || status.Percent == nil {
		return 0, false
	}
	return int64(*status.Percent), true
}
