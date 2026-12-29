package control

import (
	"context"
	"errors"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ControlMetrics holds Prometheus metrics for the HelmsmanControl stream ingress.
type ControlMetrics struct {
	// PullAdmissionMisses counts playable buffers healed without a pending admission.
	PullAdmissionMisses *prometheus.CounterVec
	// PublisherAdmissionDuration records request-owned phase durations in seconds.
	// Labels are fixed phase/outcome enums; identities never become labels.
	PublisherAdmissionDuration *prometheus.HistogramVec
	// PublisherRecoveryOldestPending is the oldest queued item's Unix timestamp,
	// or zero for an empty queue. Its age remains observable during an outage.
	PublisherRecoveryOldestPending *prometheus.GaugeVec
	// MistTriggers counts MistTrigger messages received/processed over the HelmsmanControl stream.
	// Labels: trigger_type, blocking ("true"|"false"), status
	MistTriggers *prometheus.CounterVec
	// PlaybackUnavailable counts viewer triggers answered as unavailable.
	// Labels: trigger_type (PLAY_REWRITE|USER_NEW), reason (the fixed set
	// playbackUnavailableReason returns).
	PlaybackUnavailable *prometheus.CounterVec
	// RelayForwards counts cross-instance relay attempts and outcomes.
	// Labels: command_type, status
	RelayForwards *prometheus.CounterVec
	// ArtifactSyncOutcomes counts SyncComplete outcomes reported by Helmsman.
	// Labels: outcome ("success"|"failed"|"lost_local"|"dtsh_failed").
	// outcome="lost_local" is terminal data loss (the local source was gone
	// before the S3 sync succeeded and is never retried) — alert on its rate.
	// outcome="dtsh_failed" is a retryable incremental .dtsh index sync failure.
	ArtifactSyncOutcomes *prometheus.CounterVec
	// ArtifactDeletionOutcomes counts point-deletion database decisions.
	// Labels: outcome (applied|fenced|absent|parent_missing|error).
	ArtifactDeletionOutcomes *prometheus.CounterVec
	// MediaRequestCentralRPCs counts logical Commodore, Quartermaster, and
	// Purser client invocations made beneath a media request. Retries inside the
	// failsafe interceptor are intentionally not counted. Labels are bounded
	// path/service/method enums; object and tenant identifiers are excluded.
	MediaRequestCentralRPCs *prometheus.CounterVec
	// NodeAdmissionEvents records durable outage-identity operations.
	// Labels: operation (load|persist|revoke|preauth|proof_prune), result
	// (success|failure|saturated).
	NodeAdmissionEvents *prometheus.CounterVec
	// AdmissionPayloadCrypto records the bounded legacy/v2 open and migration
	// outcomes for durable push-target activation payloads.
	// Labels: format (plaintext|v1|v2), result (opened|migrated|error).
	AdmissionPayloadCrypto *prometheus.CounterVec
	// RestreamReconcile records desired-state command delivery and correlated
	// acknowledgements. Labels are bounded operation/outcome enums and never
	// contain tenant, stream, node, or target identifiers.
	RestreamReconcile *prometheus.CounterVec
	// OfflineEffectDeadLetters records terminal offline obligations and late
	// correlated acknowledgements that revive them. Labels: outcome
	// (retained|revived).
	OfflineEffectDeadLetters *prometheus.CounterVec
	// StreamTranscodeDegraded counts transcode processes Mist replaced after a
	// hard failure (PROCESS_REPLACE). Labels: failed_process_type, stream_kind
	// (live|pull|processing|other), replaced ("true"|"false"|"deferred").
	StreamTranscodeDegraded *prometheus.CounterVec
	// ProcessingResultsIgnored counts Helmsman processing results Foghorn
	// refused to apply. Labels: status (reported status), reason (unknown_job|
	// inactive_job|unassigned_job|node_mismatch).
	ProcessingResultsIgnored *prometheus.CounterVec
	ProcessingWaitingJobs    *prometheus.GaugeVec
	// ChaptersFailed counts DVR chapters driven to a terminal failed state.
	// Labels: state (failed_source_missing|failed_permanent).
	ChaptersFailed *prometheus.CounterVec
	// LiveViewerNoPublisher counts live viewer resolves refused because the
	// stream has no present publisher. Labels: path (http|grpc), state
	// (starting|offline), logged ("true" for the one refusal per stream per
	// minute that is also logged).
	LiveViewerNoPublisher *prometheus.CounterVec
	// MediaIndexVerifications counts stored media indexes read by the
	// verifier. Labels: result (ok|unreadable|duration|identity).
	MediaIndexVerifications *prometheus.CounterVec
	// MediaIndexRepairs counts what the verifier did with a bad stored index.
	// Labels: outcome (queued: retired and its rebuild queued; queue_failed:
	// retired, rebuild not queued; exhausted: past the attempt limit, left
	// in place and reported).
	MediaIndexRepairs *prometheus.CounterVec
	// MediaIndexProblems is the number of stored indexes found not to describe
	// their media. Labels: state (repairable|unrepairable). A cell-wide count:
	// every replica reads the same rows.
	MediaIndexProblems *prometheus.GaugeVec
}

// ObserveMediaIndexVerification counts one stored index read by the verifier.
func ObserveMediaIndexVerification(result string) {
	if controlMetrics == nil || controlMetrics.MediaIndexVerifications == nil {
		return
	}
	controlMetrics.MediaIndexVerifications.WithLabelValues(result).Inc()
}

// ObserveMediaIndexRepair counts one decision about a bad stored index.
func ObserveMediaIndexRepair(outcome string) {
	if controlMetrics == nil || controlMetrics.MediaIndexRepairs == nil {
		return
	}
	controlMetrics.MediaIndexRepairs.WithLabelValues(outcome).Inc()
}

// SetMediaIndexProblems sets the cell's counts of bad stored indexes.
func SetMediaIndexProblems(repairable, unrepairable int64) {
	if controlMetrics == nil || controlMetrics.MediaIndexProblems == nil {
		return
	}
	controlMetrics.MediaIndexProblems.WithLabelValues("repairable").Set(float64(repairable))
	controlMetrics.MediaIndexProblems.WithLabelValues("unrepairable").Set(float64(unrepairable))
}

func ProcessingWaitingMetricsEnabled() bool {
	return controlMetrics != nil && controlMetrics.ProcessingWaitingJobs != nil
}

func ObserveProcessingWaiting(counts map[string]int64) {
	if !ProcessingWaitingMetricsEnabled() {
		return
	}
	for _, reason := range []string{"memory", "slots", "fitting_node_unavailable", "cluster_unavailable"} {
		controlMetrics.ProcessingWaitingJobs.WithLabelValues(reason).Set(float64(counts[reason]))
	}
}

// MediaRequestContext tags a bounded request-path name. The shared service
// client interceptors invoke its observer once per logical central RPC.
func MediaRequestContext(ctx context.Context, path string) context.Context {
	return ctxkeys.WithMediaRequestRPCObserver(ctx, path, func(path, service, method string) {
		if controlMetrics == nil || controlMetrics.MediaRequestCentralRPCs == nil {
			return
		}
		controlMetrics.MediaRequestCentralRPCs.WithLabelValues(path, service, method).Inc()
	})
}

var controlMetrics *ControlMetrics

// SetMetrics configures optional Prometheus metrics for the control server.
func SetMetrics(m *ControlMetrics) {
	controlMetrics = m
}

func incMistTrigger(triggerType string, blocking bool, status string) {
	if controlMetrics == nil || controlMetrics.MistTriggers == nil {
		return
	}
	b := "false"
	if blocking {
		b = "true"
	}
	controlMetrics.MistTriggers.WithLabelValues(boundedEdgeLabel(triggerType, knownTriggerTypeLabels), b, status).Inc()
}

// TriggerTypeLabel is the metric label of a trigger type an edge reported.
func TriggerTypeLabel(triggerType string) string {
	return boundedEdgeLabel(triggerType, knownTriggerTypeLabels)
}

// Trigger and process types arrive from edges, including tenant-run ones, so
// a value outside these sets is counted as "other" rather than as a new series.
var knownTriggerTypeLabels = func() map[string]struct{} {
	known := map[string]struct{}{"stream_start": {}, "stream_stop": {}, "storage_lifecycle": {},
		"CLIENT_LIFECYCLE_BATCH": {}, "STORAGE_SNAPSHOT": {}}
	for _, triggerType := range []mist.TriggerType{
		mist.TriggerPushRewrite, mist.TriggerPlayRewrite, mist.TriggerStreamSource, mist.TriggerPushOutStart,
		mist.TriggerPushEnd, mist.TriggerPushInputClose, mist.TriggerStreamBuffer, mist.TriggerStreamEnd,
		mist.TriggerUserNew, mist.TriggerUserEnd, mist.TriggerLiveTrackList,
		mist.TriggerRecordingEnd, mist.TriggerRecordingSegment, mist.TriggerLivepeerSegmentComplete,
		mist.TriggerProcessAVSegmentComplete, mist.TriggerStreamProcess, mist.TriggerThumbnailUpdated,
		mist.TriggerStreamLifecycle, mist.TriggerClientLifecycle, mist.TriggerNodeLifecycle,
		mist.TriggerRestreamStatus, mist.TriggerRestreamStatusFinal, mist.TriggerIngestAdmissionAbandoned,
	} {
		known[string(triggerType)] = struct{}{}
	}
	return known
}()

var knownProcessTypeLabels = map[string]struct{}{"Livepeer": {}, "AV": {}, "FFMPEG": {}, "Thumbs": {}, "unknown": {}}

func boundedEdgeLabel(value string, known map[string]struct{}) string {
	if _, ok := known[value]; ok {
		return value
	}
	return "other"
}

func incRelayForward(commandType, status string) {
	if controlMetrics == nil || controlMetrics.RelayForwards == nil {
		return
	}
	controlMetrics.RelayForwards.WithLabelValues(commandType, status).Inc()
}

func incArtifactSyncOutcome(outcome string) {
	if controlMetrics == nil || controlMetrics.ArtifactSyncOutcomes == nil {
		return
	}
	controlMetrics.ArtifactSyncOutcomes.WithLabelValues(outcome).Inc()
}

func ObserveArtifactDeletionOutcome(outcome string) {
	if controlMetrics == nil || controlMetrics.ArtifactDeletionOutcomes == nil {
		return
	}
	controlMetrics.ArtifactDeletionOutcomes.WithLabelValues(outcome).Inc()
}

func incStreamTranscodeDegraded(failedProcessType, streamKind string, replaced bool) {
	if controlMetrics == nil || controlMetrics.StreamTranscodeDegraded == nil {
		return
	}
	r := "false"
	if replaced {
		r = "true"
	} else if failedProcessType == "Livepeer" && streamKind == "processing" {
		r = "deferred"
	}
	controlMetrics.StreamTranscodeDegraded.WithLabelValues(boundedEdgeLabel(failedProcessType, knownProcessTypeLabels), streamKind, r).Inc()
}

func incProcessingResultIgnored(status, reason string) {
	if controlMetrics == nil || controlMetrics.ProcessingResultsIgnored == nil {
		return
	}
	controlMetrics.ProcessingResultsIgnored.WithLabelValues(status, reason).Inc()
}

func incAdmissionPayloadCrypto(format, result string) {
	if controlMetrics == nil || controlMetrics.AdmissionPayloadCrypto == nil {
		return
	}
	controlMetrics.AdmissionPayloadCrypto.WithLabelValues(format, result).Inc()
}

func incRestreamReconcile(operation, outcome string) {
	if controlMetrics == nil || controlMetrics.RestreamReconcile == nil {
		return
	}
	controlMetrics.RestreamReconcile.WithLabelValues(operation, outcome).Inc()
}

// ObserveOfflineEffectDeadLetter records a bounded operational outcome for a
// durable offline obligation. It is exported for the background drain job.
func ObserveOfflineEffectDeadLetter(outcome string) {
	if controlMetrics == nil || controlMetrics.OfflineEffectDeadLetters == nil {
		return
	}
	controlMetrics.OfflineEffectDeadLetters.WithLabelValues(outcome).Inc()
}

func incNodeAdmissionEvent(operation, result string) {
	if controlMetrics == nil || controlMetrics.NodeAdmissionEvents == nil {
		return
	}
	controlMetrics.NodeAdmissionEvents.WithLabelValues(operation, result).Inc()
}

// ObservePublisherAdmissionPhase records one bounded phase without attaching
// stream, tenant or execution identity to operational metrics.
func ObservePublisherAdmissionPhase(phase string, started time.Time, err error) {
	if controlMetrics == nil || controlMetrics.PublisherAdmissionDuration == nil {
		return
	}
	outcome := "success"
	if err != nil {
		outcome = "error"
		if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
			outcome = "deadline"
		}
		if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
			outcome = "cancelled"
		}
	}
	controlMetrics.PublisherAdmissionDuration.WithLabelValues(phase, outcome).Observe(time.Since(started).Seconds())
}
