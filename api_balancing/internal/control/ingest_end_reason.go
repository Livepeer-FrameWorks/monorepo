package control

import (
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
)

// Ended reasons that SQL writes as literals into foghorn.ingest_sessions.ended_reason and
// foghorn.pull_ingest_sessions.ended_reason. The other reasons are declared beside the code that
// ends the session (IngestEndedNodeLost, IngestEndedAdmissionLapsed, ...).
const (
	// ingestEndedPushInputClose: Mist's PUSH_INPUT_CLOSE reported the publisher's connection closed.
	ingestEndedPushInputClose = "push_input_close"
	// ingestEndedStreamEndReaped: Mist's STREAM_END or the poller's vanish reported the buffer gone.
	ingestEndedStreamEndReaped = "stream_end_reaped"
	// ingestEndedRuntimeAbsent: Helmsman reported the session's Mist input absent.
	ingestEndedRuntimeAbsent = "runtime_absent"
	// ingestEndedPullStreamEnd: the pulled source's buffer ended on its node.
	ingestEndedPullStreamEnd = "stream_end"
	// ingestEndedSupersededPIDReuse: a newer connector reused the session's (node, PID) slot.
	ingestEndedSupersededPIDReuse = "superseded_pid_reuse"
	// ingestEndedSupersededBuffer: a newer buffer of the pulled source replaced this one on its node.
	ingestEndedSupersededBuffer = "superseded_buffer"
	// ingestEndedProjectionTimeout: the admission never crossed the source projection CAS.
	ingestEndedProjectionTimeout = "projection_timeout"
	// ingestEndedProjectionFailed: the admission's source projection failed.
	ingestEndedProjectionFailed = "projection_failed"
)

// StreamEndReason maps an ingest session's ended_reason to the end reason that stream.idle and
// stream.ended publish. It is the only place that classifies ended reasons for tenants; a reason
// it does not know publishes STREAM_END_REASON_UNSPECIFIED.
func StreamEndReason(endedReason string) publicv1.StreamEndReason {
	switch endedReason {
	case ingestEndedPushInputClose, ingestEndedStreamEndReaped, ingestEndedRuntimeAbsent, ingestEndedPullStreamEnd:
		return publicv1.StreamEndReason_STREAM_END_REASON_PUBLISHER_DISCONNECTED
	case ingestEndedSupersededPIDReuse, IngestEndedSupersededByNewNode, ingestEndedSupersededBuffer:
		return publicv1.StreamEndReason_STREAM_END_REASON_REPLACED
	case IngestEndedNodeLost, IngestEndedAbsentOnReregister, ingestEndedPlacementClaimLost,
		IngestEndedAdmissionLapsed, IngestEndedAdmissionAbandoned, ingestEndedProjectionTimeout, ingestEndedProjectionFailed:
		return publicv1.StreamEndReason_STREAM_END_REASON_PLATFORM_ENDED
	default:
		return publicv1.StreamEndReason_STREAM_END_REASON_UNSPECIFIED
	}
}

// replacedAtAdmission is the end reason of an incumbent that a newer publisher's admission ends.
// Whatever ended_reason the admission stores for it (superseded_by_new_node, superseded_pid_reuse,
// or admission_lapsed for an incumbent whose admission never completed), the tenant's newer
// publisher is what took the session over.
const replacedAtAdmission = publicv1.StreamEndReason_STREAM_END_REASON_REPLACED
