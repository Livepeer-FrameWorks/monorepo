package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/gin-gonic/gin"
)

// noProcessReplacement is the PROCESS_REPLACE answer that leaves the failed
// process disabled without starting anything in its place.
const noProcessReplacement = "[]"

var admitLiveProcessReplacement = admitLiveReplacement

// ProcessReplaceEvent is a PROCESS_REPLACE trigger from MistServer: a process
// on a stream buffer exited unrecoverably and Mist asks which configs replace it.
type ProcessReplaceEvent struct {
	StreamName  string
	ProcessType string
	Config      string // failed process config JSON, as Mist supervised it
	ExitCode    int
	ShortReason string
	Reason      string
	// ReplacementCount is the number of configs Helmsman answered with; set
	// after the replacement is decided.
	ReplacementCount int
}

// ParseProcessReplaceTrigger parses the newline-separated PROCESS_REPLACE payload.
// Format: stream_name\nprocess_type\nfailed_config_json\nexit_code\nshort_reason\nlong_reason
func ParseProcessReplaceTrigger(body []byte) (ProcessReplaceEvent, error) {
	lines := strings.Split(strings.TrimRight(string(body), "\r\n"), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) == "" {
		return ProcessReplaceEvent{}, fmt.Errorf("PROCESS_REPLACE payload too short: %d lines", len(lines))
	}
	evt := ProcessReplaceEvent{
		StreamName:  strings.TrimSpace(lines[0]),
		ProcessType: strings.TrimSpace(lines[1]),
		Config:      strings.TrimSpace(lines[2]),
	}
	if len(lines) > 3 {
		if v, err := strconv.Atoi(strings.TrimSpace(lines[3])); err == nil {
			evt.ExitCode = v
		}
	}
	if len(lines) > 4 {
		evt.ShortReason = strings.TrimSpace(lines[4])
	}
	if len(lines) > 5 {
		evt.Reason = strings.TrimSpace(strings.Join(lines[5:], "\n"))
	}
	return evt, nil
}

// processReplacementFor answers PROCESS_REPLACE. A failed Livepeer transcode
// is replaced by the equivalent local MistProcAV ladder; every other process
// type stays disabled. The replacement is derived from the failed entry alone
// because Mist layers it over the buffer's remaining processes.
func processReplacementFor(evt ProcessReplaceEvent) (string, int) {
	var failed map[string]interface{}
	if err := json.Unmarshal([]byte(evt.Config), &failed); err != nil || failed == nil {
		return noProcessReplacement, 0
	}
	processName := evt.ProcessType
	if name, ok := failed["process"].(string); ok && name != "" {
		processName = name
	}
	if processName != "Livepeer" {
		return noProcessReplacement, 0
	}
	failed["process"] = "Livepeer"
	wrapped, err := json.Marshal([]map[string]interface{}{failed})
	if err != nil {
		return noProcessReplacement, 0
	}
	local := mist.ReplaceLivepeerWithLocal(string(wrapped))
	// ReplaceLivepeerWithLocal returns its input unchanged when it cannot parse
	// it; answering with the failed Livepeer config would restart the failure.
	if mist.HasLivepeerProcesses(local) {
		return noProcessReplacement, 0
	}
	var replacements []map[string]interface{}
	if err := json.Unmarshal([]byte(local), &replacements); err != nil || len(replacements) == 0 {
		return noProcessReplacement, 0
	}
	return local, len(replacements)
}

func processReplaceReason(evt ProcessReplaceEvent) string {
	switch {
	case evt.ShortReason != "" && evt.Reason != "":
		return evt.ShortReason + ": " + evt.Reason
	case evt.Reason != "":
		return evt.Reason
	default:
		return evt.ShortReason
	}
}

// reportStreamTranscodeDegraded is replaceable in tests; production sends the
// control message to Foghorn.
var reportStreamTranscodeDegraded = func(evt ProcessReplaceEvent) error {
	return control.SendStreamTranscodeDegraded(evt.StreamName, evt.ProcessType, processReplaceReason(evt), evt.ReplacementCount)
}

func reportProcessDegradation(evt ProcessReplaceEvent) {
	report, log := reportStreamTranscodeDegraded, logger
	go func() {
		if err := report(evt); err != nil {
			log.WithError(err).WithField("stream", evt.StreamName).Warn("Failed to report transcode degradation to Foghorn")
		}
	}()
}

// HandleProcessReplace handles the blocking PROCESS_REPLACE trigger. It answers
// locally so a replacement never waits on the control plane, then reports the
// degradation to Foghorn and to any processing job running on the stream.
func HandleProcessReplace(c *gin.Context) {
	arrived := time.Now()
	incMistWebhook("PROCESS_REPLACE", "received")

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		incMistWebhook("PROCESS_REPLACE", "read_error")
		logger.WithError(err).Error("Failed to read PROCESS_REPLACE body")
		c.String(http.StatusOK, noProcessReplacement)
		return
	}
	evt, err := ParseProcessReplaceTrigger(body)
	if err != nil {
		incMistWebhook("PROCESS_REPLACE", "parse_error")
		logger.WithError(err).Error("Failed to parse PROCESS_REPLACE trigger")
		c.String(http.StatusOK, noProcessReplacement)
		return
	}
	// The VOD job owns memory admission and a source restart. Starting local
	// encoders in this blocking trigger would bypass that reservation.
	if strings.HasPrefix(evt.StreamName, "processing+") {
		RouteProcessReplace(evt)
		if evt.ShortReason != "SOURCE_ROTATED" && !expectedSourceCodecRoute(evt.ProcessType, evt.ShortReason, evt.Reason) {
			if _, count := processReplacementFor(evt); count > 0 {
				// No replacement is running until the job admits its local work.
				reportProcessDegradation(evt)
			}
		}
		logger.WithField("stream", evt.StreamName).Info("PROCESS_REPLACE: VOD job must admit its local ladder before restart")
		c.String(http.StatusOK, noProcessReplacement)
		return
	}

	replacement, count := processReplacementFor(evt)
	if count > 0 {
		// Read the local MistProcAV's dialect while memory admission runs.
		prefetchLocalMistAVDialect()
	}
	evt.ReplacementCount = count
	fields := logging.Fields{
		"stream":            evt.StreamName,
		"process_type":      evt.ProcessType,
		"exit_code":         evt.ExitCode,
		"short_reason":      evt.ShortReason,
		"reason":            evt.Reason,
		"replacement_count": count,
	}
	if count == 0 {
		incMistWebhook("PROCESS_REPLACE", "no_replacement")
		logger.WithFields(fields).Warn("PROCESS_REPLACE: no replacement for failed process; it stays disabled")
		c.String(http.StatusOK, noProcessReplacement)
		return
	}

	replacement, err = admitLiveProcessReplacement(evt, replacement)
	if err != nil {
		var capacity *processingCapacityError
		if errors.As(err, &capacity) && !capacity.nodeTooSmall {
			incMistWebhook("PROCESS_REPLACE", "admission_waiting")
			logger.WithError(err).WithFields(logging.Fields{"stream": evt.StreamName, "wait_reason": "memory"}).Info("PROCESS_REPLACE: local ladder waits for memory; admission will be retried")
			c.JSON(http.StatusOK, gin.H{"wait_reason": "memory", "retry_after_ms": 1000})
			return
		}
		var admission *processingAdmissionError
		if errors.As(err, &admission) {
			incMistWebhook("PROCESS_REPLACE", "admission_waiting")
			logger.WithError(err).WithFields(logging.Fields{"stream": evt.StreamName, "wait_reason": "node_unavailable"}).Warn("PROCESS_REPLACE: local ladder waits for node inventory; admission will be retried")
			c.JSON(http.StatusOK, gin.H{"wait_reason": "node_unavailable", "retry_after_ms": 1000})
			return
		}
		evt.ReplacementCount = 0
		RouteProcessReplace(evt)
		incMistWebhook("PROCESS_REPLACE", "admission_refused")
		failure := evt
		failure.ShortReason = "LOCAL_ADMISSION_REFUSED"
		failure.Reason = err.Error()
		reportProcessDegradation(failure)
		logger.WithError(err).WithField("stream", evt.StreamName).Warn("PROCESS_REPLACE: local ladder could not be admitted")
		c.String(http.StatusOK, noProcessReplacement)
		return
	}
	var admitted []json.RawMessage
	if err := json.Unmarshal([]byte(replacement), &admitted); err != nil {
		logger.WithError(err).WithField("stream", evt.StreamName).Warn("PROCESS_REPLACE: admitted policy is invalid")
		c.String(http.StatusOK, noProcessReplacement)
		return
	}
	evt.ReplacementCount = len(admitted)
	fields["replacement_count"] = evt.ReplacementCount
	replacement = avOptionsForTrigger(replacement, arrived)
	RouteProcessReplace(evt)
	if evt.ProcessType == "Livepeer" && evt.ShortReason == "SOURCE_ROTATED" {
		incMistWebhook("PROCESS_REPLACE", "routed")
		fields["routing"] = "source_rotated"
		logger.WithFields(fields).Info("PROCESS_REPLACE: local MistProcAV renders the rotated source upright")
		c.String(http.StatusOK, replacement)
		return
	}
	if expectedSourceCodecRoute(evt.ProcessType, evt.ShortReason, evt.Reason) {
		incMistWebhook("PROCESS_REPLACE", "routed")
		fields["routing"] = "source_codec_unsupported"
		logger.WithFields(fields).Info("PROCESS_REPLACE: local MistProcAV decodes the source codec")
		c.String(http.StatusOK, replacement)
		return
	}
	incMistWebhook("PROCESS_REPLACE", "replaced")
	logger.WithFields(fields).Warn("PROCESS_REPLACE: replacing failed Livepeer transcode with local MistProcAV renditions")
	reportProcessDegradation(evt)
	c.String(http.StatusOK, replacement)
}

func expectedSourceCodecRoute(process, shortReason, reason string) bool {
	return process == "Livepeer" && shortReason == "SOURCE_CODEC_UNSUPPORTED"
}

var (
	processReplaceListeners   = map[string]chan ProcessReplaceEvent{}
	processReplaceListenersMu sync.Mutex
)

// RegisterProcessReplaceListener routes PROCESS_REPLACE answers for a stream to
// the processing job running on it.
func RegisterProcessReplaceListener(streamName string) chan ProcessReplaceEvent {
	processReplaceListenersMu.Lock()
	defer processReplaceListenersMu.Unlock()
	ch := make(chan ProcessReplaceEvent, 4)
	processReplaceListeners[streamName] = ch
	return ch
}

func UnregisterProcessReplaceListener(streamName string) {
	processReplaceListenersMu.Lock()
	defer processReplaceListenersMu.Unlock()
	delete(processReplaceListeners, streamName)
}

// RouteProcessReplace delivers an answered replacement to the stream's
// processing job. Live streams have no listener; the trigger answer alone
// drives their replacement.
func RouteProcessReplace(evt ProcessReplaceEvent) {
	processReplaceListenersMu.Lock()
	ch, ok := processReplaceListeners[evt.StreamName]
	processReplaceListenersMu.Unlock()
	if !ok {
		return
	}
	select {
	case ch <- evt:
	default:
		logger.WithField("stream_name", evt.StreamName).Warn("PROCESS_REPLACE listener queue full; event dropped")
	}
}
