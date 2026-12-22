package triggers

import "github.com/prometheus/client_golang/prometheus"

// ProcessorMetrics holds optional Prometheus metrics for trigger processing and fan-out.
type ProcessorMetrics struct {
	// DoubtedViewerReports counts final viewer reports whose duration or bytes
	// contradict what this replica observed. The reports are still accepted.
	DoubtedViewerReports *prometheus.CounterVec
	// AbsentResourceReports counts terminal reports discarded after definitive resource absence.
	AbsentResourceReports prometheus.Counter

	// BillingCacheEvents counts tenant billing cache outcomes. Labels contain
	// only the bounded outcome enum and never tenant or stream identifiers.
	BillingCacheEvents *prometheus.CounterVec

	// DecklogTriggerSends counts attempts and results when forwarding MistTriggers to Decklog.
	// Labels: trigger_type, status
	DecklogTriggerSends *prometheus.CounterVec

	// ServiceResolutionRejected counts service-discovery resolutions that ended without
	// a usable target. Labels: reason ("service_unavailable"), service ("livepeer-gateway").
	ServiceResolutionRejected *prometheus.CounterVec

	// PlaybackDenyTotal counts every USER_NEW deny by structured reason. Used to
	// distinguish customer-side outages from attack traffic in alerting.
	// Labels: reason (bounded enum: jwt-expired, webhook-timeout, policy-fetch-failed, ...).
	PlaybackDenyTotal *prometheus.CounterVec

	// PlaybackWebhookErrors counts webhook-specific failures separately so an
	// on-call alert can route customer-webhook outages without firing on
	// JWT/policy denials. Bumped only when the deny reason starts with "webhook-".
	// Labels: class (suffix after "webhook-": timeout, blocked-ssrf, deny-403, ...).
	PlaybackWebhookErrors *prometheus.CounterVec

	// ClientLifecycleBatchDrops counts CLIENT_LIFECYCLE_BATCH outcomes for the
	// per-(tenant, stream, node) batcher. QoE samples are lossy by contract — a
	// failed batch send is logged and dropped after one retry rather than
	// blocking the trigger processor.
	// Labels: reason ("send_failed", "retry_succeeded").
	ClientLifecycleBatchDrops *prometheus.CounterVec

	// DrainDispatch counts prior-owner drain dispatches by the admission-effects worker — issued
	// when a DB-confirmed projection change moves the source to a different node. A failed dispatch
	// releases the obligation's lease for retry, and completion is the generation-correlated
	// DrainStreamResponse; a persistently non-zero failed rate correlates with viewers lingering on
	// a replaced publisher's stale buffer until Mist's natural session timeout.
	// Labels: result ("ok", "failed").
	DrainDispatch *prometheus.CounterVec

	// MediaAuthorityLocalReads records bounded durable-authority lookup
	// outcomes. Labels: index (playback_id/internal_name/tenant/
	// publishing_credential/tenant_ingest) and outcome
	// (absent/unready/valid/soft_expired/hard_expired/denied/error).
	MediaAuthorityLocalReads *prometheus.CounterVec

	// MediaAuthorityShadow records why a connected decision did or did not
	// promote an exact signed authority version. Labels: outcome.
	MediaAuthorityShadow *prometheus.CounterVec

	// RollingUpgradeFallbacks counts optional-field compatibility branches.
	// Labels: contract (push_targets_complete_absent).
	RollingUpgradeFallbacks *prometheus.CounterVec

	// RestreamFinalFences records final-fact Mist identity decisions. Labels:
	// outcome (bound_from_final, accepted_unbound, missing_reported_id,
	// mist_id_mismatch, bind_failed). Values never contain tenant, stream, or
	// target identity.
	RestreamFinalFences *prometheus.CounterVec

	// ReportAttribution counts node reports about a tenant's media that were
	// not attributed on the reporting cluster's current entitlement. Labels:
	// trigger_type and outcome (session_bound, deferred, refused). The node,
	// cluster and claimed tenant of a refusal are in its log line.
	ReportAttribution *prometheus.CounterVec
}
