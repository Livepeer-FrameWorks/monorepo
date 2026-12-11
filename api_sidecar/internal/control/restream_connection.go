package control

import (
	"context"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Mist fires PUSH_OUT_START before the push's output process exists, so the
// trigger proves only that a connection will be attempted: the destination
// policy, DNS, TCP or the destination itself can still refuse it. A managed
// target therefore reports pushing only once Mist's push status shows the
// output sending media to it. A watch polls push_list for that until the
// output sends media, exits, or the watch window ends.
// restreamConnectionWindow bounds one watch. Mist ends an output that cannot
// connect long before it, and a retry announces a fresh watch.
const restreamConnectionWindow = 5 * time.Minute

var (
	sendRestreamStatus           = SendRestreamStatus
	listRestreamPushes           = listLocalMistPushes
	restreamConnectionPollPeriod = time.Second
	// restreamConnectionListWindow bounds the wait for the announced output to
	// appear in push_list; Mist starts it right after the trigger answers.
	restreamConnectionListWindow = 30 * time.Second
)

// restreamConnectionWatch is the one watch per stream and destination.
// renewed is set when PUSH_OUT_START announces another output while the watch
// runs, so the output it saw exiting does not end the watch for the retry.
type restreamConnectionWatch struct {
	renewed bool
}

var restreamConnectionWatches = struct {
	sync.Mutex
	active map[string]*restreamConnectionWatch
}{active: make(map[string]*restreamConnectionWatch)}

func restreamConnectionKey(streamName, targetURI string) string {
	return streamName + "\x00" + strings.TrimSpace(targetURI)
}

func restreamConnectionWatchActive(streamName, targetURI string) bool {
	restreamConnectionWatches.Lock()
	defer restreamConnectionWatches.Unlock()
	_, active := restreamConnectionWatches.active[restreamConnectionKey(streamName, targetURI)]
	return active
}

func listLocalMistPushes(logger logging.Logger) ([]mist.PushInfo, error) {
	client := mist.NewClient(logger, appconfig.MistClient())
	if cfg := currentConfig; cfg != nil && cfg.MistServerURL != "" {
		client.BaseURL = cfg.MistServerURL
	}
	return client.PushList()
}

// HandleRestreamPushOutStart reports whether PUSH_OUT_START announced an
// output for a managed restream target and, if so, watches that output so the
// target reports pushing once it sends media.
func HandleRestreamPushOutStart(_ context.Context, streamName, targetURI string, logger logging.Logger) bool {
	if _, managed := ResolveRestreamTarget(streamName, 0, targetURI, ""); !managed {
		return false
	}
	key := restreamConnectionKey(streamName, targetURI)
	restreamConnectionWatches.Lock()
	if watch, running := restreamConnectionWatches.active[key]; running {
		watch.renewed = true
		restreamConnectionWatches.Unlock()
		return true
	}
	restreamConnectionWatches.active[key] = &restreamConnectionWatch{}
	restreamConnectionWatches.Unlock()
	go watchRestreamConnection(key, streamName, targetURI, logger)
	return true
}

func watchRestreamConnection(key, streamName, targetURI string, logger logging.Logger) {
	defer func() {
		restreamConnectionWatches.Lock()
		delete(restreamConnectionWatches.active, key)
		restreamConnectionWatches.Unlock()
	}()
	targetURI = strings.TrimSpace(targetURI)
	started := time.Now()
	seen := false
	for time.Since(started) < restreamConnectionWindow {
		time.Sleep(restreamConnectionPollPeriod)
		if _, managed := ResolveRestreamTarget(streamName, 0, targetURI, ""); !managed {
			return
		}
		observedAt := time.Now()
		pushes, err := listRestreamPushes(logger)
		if err != nil {
			continue
		}
		listed, sending := restreamOutputState(pushes, streamName, targetURI)
		if sending {
			reportRestreamConnected(streamName, targetURI, observedAt, logger)
			return
		}
		if listed {
			seen = true
			continue
		}
		restreamConnectionWatches.Lock()
		watch := restreamConnectionWatches.active[key]
		renewed := watch != nil && watch.renewed
		if renewed {
			watch.renewed = false
		}
		restreamConnectionWatches.Unlock()
		if renewed {
			seen, started = false, time.Now()
			continue
		}
		if seen || time.Since(started) >= restreamConnectionListWindow {
			return
		}
	}
}

// restreamOutputState reports whether push_list holds an output of the stream
// to the destination, and whether any such output has sent media.
func restreamOutputState(pushes []mist.PushInfo, streamName, targetURI string) (listed, sending bool) {
	for _, push := range pushes {
		if push.StreamName != streamName || strings.TrimSpace(push.TargetURI) != targetURI {
			continue
		}
		listed = true
		if mist.ParsePushProgress(push.Status).MediaSentMs > 0 {
			return true, true
		}
	}
	return listed, false
}

func reportRestreamConnected(streamName, targetURI string, observedAt time.Time, logger logging.Logger) {
	report, managed := ResolveRestreamTarget(streamName, 0, targetURI, "")
	if !managed {
		return
	}
	report.State = ipcpb.RestreamState_RESTREAM_STATE_PUSHING
	report.Reason = ipcpb.RestreamReason_RESTREAM_REASON_CONNECTED
	report.StartedAtMs = observedAt.UnixMilli()
	if err := sendRestreamStatus(context.Background(), report, logger); err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"stream_name": streamName, "target_id": report.GetTargetId(),
		}).Warn("Failed to report restream connected status")
	}
}
