package database

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Engine identifies the database protocol used by a capability probe.
type Engine string

const (
	EnginePostgres   Engine = "postgres"
	EngineClickHouse Engine = "clickhouse"
)

// Capability is a deliberately small executable requirement of a service
// binary. Probe must be read-only and return without consuming application
// data: a probe that names relations ends in LIMIT 0, so the engine plans it
// and reads nothing. These probes complement the migration ledger; they are
// not another desired-schema manifest.
type Capability struct {
	Name   string
	Engine Engine
	Probe  string
	// Executes marks a probe whose requirement is only proven by running it,
	// such as an engine feature a cluster can disable. It reads no relation,
	// so it cannot end in LIMIT 0 and stays cheap when run.
	Executes     bool
	IntroducedIn string
}

// CapabilityError identifies the binary requirement that the live engine did
// not satisfy, so startup and operator diagnostics can name the exact repair.
type CapabilityError struct {
	Service    string
	Capability string
	Engine     Engine
	Err        error
}

func (e *CapabilityError) Error() string {
	return fmt.Sprintf("%s requires %s capability %q: %v; apply the release migrations before starting this binary", e.Service, e.Engine, e.Capability, e.Err)
}

func (e *CapabilityError) Unwrap() error { return e.Err }

var capabilityCatalog = map[string][]Capability{
	"bosun": {
		{Name: "tenant endpoints and secrets", Engine: EnginePostgres, Probe: "SELECT e.tenant_id, e.id, e.event_types, e.api_version, e.status, e.consecutive_failures, e.failing_since, s.secret_ciphertext, s.state, s.expires_at FROM bosun.webhook_endpoints e JOIN bosun.webhook_endpoint_secrets s ON s.tenant_id = e.tenant_id AND s.endpoint_id = e.id LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "delivery ledger leasing", Engine: EnginePostgres, Probe: "SELECT tenant_id, id, endpoint_id, event_id, kind, status, attempts, next_attempt_at, lease_token, leased_until, replay_count FROM bosun.webhook_deliveries LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "event ledger", Engine: EnginePostgres, Probe: "SELECT tenant_id, event_id, event_type, schema_name, payload, occurred_at, received_at FROM bosun.webhook_events LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "disable notification outbox", Engine: EnginePostgres, Probe: "SELECT tenant_id, id, endpoint_id, kind, attempts, next_attempt_at, lease_token, completed_at FROM bosun.webhook_notification_outbox LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "domain event outbox", Engine: EnginePostgres, Probe: "SELECT event_id, event_type, tenant_id, lease_token, completed_at FROM bosun.domain_event_outbox LIMIT 0", IntroducedIn: "v0.3.11"},
	},
	"commodore": {
		{Name: "account security sessions", Engine: EnginePostgres, Probe: "SELECT s.tenant_id, s.user_id, s.device_key, d.last_seen_at FROM commodore.auth_sessions s LEFT JOIN commodore.auth_session_devices d ON d.tenant_id=s.tenant_id AND d.user_id=s.user_id AND d.device_key=s.device_key LIMIT 0", IntroducedIn: "v0.3.15"},
		{Name: "security email outbox", Engine: EnginePostgres, Probe: "SELECT tenant_id, user_id, purpose, status, payload FROM commodore.account_email_outbox LIMIT 0", IntroducedIn: "v0.3.15"},
		{Name: "email link requests", Engine: EnginePostgres, Probe: "SELECT user_id, tenant_id, session_id, email, password_hash, token_hash, expires_at FROM commodore.email_link_requests LIMIT 0", IntroducedIn: "v0.3.25"},
		{Name: "publisher lease execution fencing", Engine: EnginePostgres, Probe: "SELECT s.tenant_id, s.active_ingest_node_id, s.active_ingest_control_cell_id, a.execution_token FROM commodore.streams s LEFT JOIN commodore.publisher_lease_abandonments a ON false LIMIT 0", IntroducedIn: "v0.3.14"},
		{Name: "media cell activation edge", Engine: EnginePostgres, Probe: "SELECT cell_id, activation_schema_version FROM commodore.media_cell_placement_capabilities LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "media authority target retirement", Engine: EnginePostgres, Probe: "SELECT correction_until FROM commodore.media_authority_targets LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "media authority recipient validity", Engine: EnginePostgres, Probe: "SELECT correction_until FROM commodore.media_authority_deliveries LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "actionable media authority rejections", Engine: EnginePostgres, Probe: "SELECT authority_kind, authority_id, authority_version, cell_id FROM commodore.media_authority_actionable_rejections LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "media placement revisions", Engine: EnginePostgres, Probe: "SELECT tenant_id, scope_kind, scope_id, revision, policy_payload, active_revision, active_policy_payload FROM commodore.media_placement_policies LIMIT 0"},
		{Name: "media placement apply receipts", Engine: EnginePostgres, Probe: "SELECT tenant_id, idempotency_key, request_sha256, revision, parent_revision, rollout_status FROM commodore.media_placement_changes LIMIT 0"},
		{Name: "wallet authentication", Engine: EnginePostgres, Probe: "SELECT wallet_address, chain_id, message_hash, expires_at, consumed_at FROM commodore.wallet_auth_challenges LIMIT 0"},
		{Name: "stream cleanup outbox", Engine: EnginePostgres, Probe: "SELECT tenant_id, stream_id, status, next_attempt_at, lease_token FROM commodore.stream_cleanup_outbox LIMIT 0"},
		{Name: "artifact creation acknowledgement leasing", Engine: EnginePostgres, Probe: "SELECT tenant_id, kind, artifact_hash, command_ack_pending, command_ack_next_at, command_ack_leased_until, command_ack_lease_token FROM commodore.artifact_creation_intents LIMIT 0"},
	},
	"foghorn": {
		{Name: "media authority recovery confirmation", Engine: EnginePostgres, Probe: "SELECT authority_id, confirmed_at FROM foghorn.media_authorities LIMIT 0", IntroducedIn: "v0.3.11"},
		{Name: "ingest admission fencing", Engine: EnginePostgres, Probe: "SELECT id, tenant_id, node_id, stream_internal_name, connector_pid, projection_state, source_revision FROM foghorn.ingest_sessions LIMIT 0"},
		{Name: "publisher admission operations", Engine: EnginePostgres, Probe: "SELECT foghorn.prepare_publisher_admission_v1(NULL::jsonb), foghorn.confirm_publisher_admission_v1(NULL::jsonb), foghorn.settle_publisher_admission_v1(NULL::jsonb) LIMIT 0", IntroducedIn: "v0.3.14"},
		{Name: "publisher settlement queues", Engine: EnginePostgres, Probe: "SELECT publisher_sessions_settled_at, publisher_lease_settled_at FROM foghorn.ingest_admission_abandonments LIMIT 0", IntroducedIn: "v0.3.14"},
		{Name: "ingest session publisher address", Engine: EnginePostgres, Probe: "SELECT publisher_address FROM foghorn.ingest_sessions LIMIT 0", IntroducedIn: "v0.3.19"},
		{Name: "restream activation-attempt fencing", Engine: EnginePostgres, Probe: "SELECT source_generation, target_revision, activation_attempt, mist_push_ids FROM foghorn.admission_push_target_revisions LIMIT 0"},
		{Name: "cell storage identity", Engine: EnginePostgres, Probe: "SELECT backend_id, bucket, endpoint, region, prefix FROM foghorn.cell_storage_identity LIMIT 0"},
		{Name: "artifact placement stable identity", Engine: EnginePostgres, Probe: "SELECT a.artifact_hash, a.tenant_id, n.node_id, n.last_emitted_version FROM foghorn.artifacts a LEFT JOIN foghorn.artifact_nodes n ON n.artifact_hash = a.artifact_hash LIMIT 0"},
		{Name: "artifact reconciliation cursors", Engine: EnginePostgres, Probe: "SELECT id, last_hash FROM foghorn.active_object_key_backfill_cursor LIMIT 0"},
		{Name: "operator restore durations", Engine: EnginePostgres, Probe: "SELECT restored_duration_ms, replaced_duration_ms FROM foghorn.operator_asset_restores LIMIT 0", IntroducedIn: "v0.3.26"},
		{Name: "operator DVR segment repairs", Engine: EnginePostgres, Probe: "SELECT r.repair_id, r.segment_sequences, r.chapter_ids, e.request_id, e.files FROM foghorn.operator_dvr_segment_repairs r CROSS JOIN foghorn.dvr_segment_repair_edge_requests e LIMIT 0", IntroducedIn: "v0.3.26"},
	},
	"lookout": {
		{Name: "verified cluster owner scopes", Engine: EnginePostgres, Probe: "SELECT cluster_id, scope, tenant_id, verified, source_updated_at FROM lookout.cluster_scopes LIMIT 0"},
		{Name: "incident scope and lifecycle", Engine: EnginePostgres, Probe: "SELECT id, scope, tenant_id, group_key, status, resolution FROM lookout.incidents LIMIT 0"},
		{Name: "notification outbox leasing and retention", Engine: EnginePostgres, Probe: "SELECT channel, attempts, next_attempt_at, lease_token, last_error, delivered_at, failed_at FROM lookout.notification_outbox LIMIT 0"},
		{Name: "operator activity outbox", Engine: EnginePostgres, Probe: "SELECT source_event_id, event_type, tenant_id, channel, attempts, next_attempt_at, lease_token, delivered_at, failed_at FROM lookout.operator_activity_outbox LIMIT 0", IntroducedIn: "v0.3.9"},
		{Name: "public platform issue publications", Engine: EnginePostgres, Probe: "SELECT i.public_id, i.published_revision, p.delivery_state, p.discord_message_id, p.lease_token, o.request_id FROM lookout.platform_issues i LEFT JOIN lookout.platform_issue_updates p ON p.tenant_id = i.tenant_id AND p.issue_id = i.id LEFT JOIN lookout.platform_issue_operations o ON o.tenant_id = i.tenant_id AND o.issue_id = i.id LIMIT 0", IntroducedIn: "v0.3.19"},
	},
	"navigator": {
		{Name: "tenant edge apply state", Engine: EnginePostgres, Probe: "SELECT tenant_id, cluster_id, node_id, bundle_id, state, last_seed_version, last_delivery_sequence FROM navigator.tenant_edge_apply_state LIMIT 0"},
		{Name: "tenant alias retirement queue", Engine: EnginePostgres, Probe: "SELECT tenant_id, subdomain, requested_at, attempts, last_error FROM navigator.tenant_alias_retirements LIMIT 0"},
		{Name: "certificate order retries", Engine: EnginePostgres, Probe: "SELECT order_key, failures, next_attempt_at FROM navigator.certificate_order_retries LIMIT 0", IntroducedIn: "v0.3.26"},
	},
	"network-observer": {
		{Name: "durable network observation inbox", Engine: EnginePostgres, Probe: "SELECT i.tenant_id,i.id,i.status,i.error_code,i.payload,l.pending_bytes,l.last_processed_at FROM network_observer.observation_inbox i,network_observer.inbox_limits l LIMIT 0", IntroducedIn: "v0.3.16"},
		{Name: "network inventory and assignments", Engine: EnginePostgres, Probe: "SELECT r.tenant_id, r.id, r.document, e.document, o.document, a.document FROM network_observer.resources r, network_observer.endpoints e, network_observer.observers o, network_observer.assignments a LIMIT 0", IntroducedIn: "v0.3.13"},
		{Name: "network observation receipt and outbox", Engine: EnginePostgres, Probe: "SELECT l.tenant_id, r.id, r.digest, r.received_at, o.payload, o.next_attempt_at, o.attempts FROM network_observer.scheduler_lock l, network_observer.ingest_receipts r, network_observer.telemetry_outbox o LIMIT 0", IntroducedIn: "v0.3.13"},
		{Name: "network observation rejection counts", Engine: EnginePostgres, Probe: "SELECT tenant_id, observer_id, error_code, records FROM network_observer.inbox_rejections LIMIT 0", IntroducedIn: "v0.3.19"},
	},
	"periscope-ingest": {
		{Name: "node bandwidth capacity", Engine: EngineClickHouse, Probe: "SELECT egress_budget, budget_source FROM periscope.node_state_current LIMIT 0", IntroducedIn: "v0.3.16"},
		{Name: "subsecond viewer lifecycle", Engine: EngineClickHouse, Probe: "SELECT tenant_id, source_timestamp_ms FROM periscope.viewer_connection_events LIMIT 0", IntroducedIn: "v0.3.14"},
		{Name: "viewer referrer and user agent", Engine: EngineClickHouse, Probe: "SELECT referrer, user_agent FROM periscope.viewer_connection_events LIMIT 0", IntroducedIn: "v0.3.19"},
		{Name: "network observations and snapshot rollups", Engine: EngineClickHouse, Probe: "SELECT n.tenant_id, n.event_id, n.inserted_at, n.accounting_version, toTypeName(r.latency_state), toTypeName(r.duration_ratio_state), r.snapshot_version, w.service_charge_numerator, w.accepted_source_ms, g.gateway_id, g.latency_sum FROM periscope.network_observations n, periscope.network_observation_rollups r, periscope.network_work_rollups w, periscope.network_gateway_rollups g LIMIT 0", IntroducedIn: "v0.3.13"},
		{Name: "distributed ledger-worker locking", Engine: EnginePostgres, Probe: "SELECT pg_try_advisory_xact_lock(hashtext('periscope-ingest:capability'))", Executes: true},
		{Name: "API delivery identity", Engine: EngineClickHouse, Probe: "SELECT tenant_id, source_event_id, ingested_at_ms FROM periscope.api_requests LIMIT 0"},
		{Name: "viewer attribution", Engine: EngineClickHouse, Probe: "SELECT tenant_id, cluster_id, node_id, session_id FROM periscope.viewer_connection_events LIMIT 0"},
		{Name: "domain event projections", Engine: EngineClickHouse, Probe: "SELECT a.tenant_id, a.artifact_id, a.version, e.actor_auth_type, e.actor_token_hash FROM periscope.artifact_state_current_v2 AS a, periscope.api_events AS e LIMIT 0", IntroducedIn: "v0.3.11"},
	},
	"periscope-query": {
		{Name: "node bandwidth capacity", Engine: EngineClickHouse, Probe: "SELECT egress_budget, budget_source FROM periscope.node_state_current LIMIT 0", IntroducedIn: "v0.3.16"},
		{Name: "subsecond viewer lifecycle", Engine: EngineClickHouse, Probe: "SELECT tenant_id, last_connected_at_ms, last_disconnected_at_ms FROM periscope.viewer_sessions_current LIMIT 0", IntroducedIn: "v0.3.14"},
		{Name: "network public and private projection", Engine: EngineClickHouse, Probe: "SELECT n.tenant_id, n.public_data, n.private_tenant_id, n.private_data, n.accounting_version, r.samples, r.qualified_samples, toTypeName(r.latency_state), toTypeName(r.duration_ratio_state), w.service_charge_numerator, w.accepted_source_ms, g.gateway_id, g.latency_sum FROM periscope.network_observations n, periscope.network_observation_rollups r, periscope.network_work_rollups w, periscope.network_gateway_rollups g LIMIT 0", IntroducedIn: "v0.3.13"},
		{Name: "delegated-token replay fencing", Engine: EnginePostgres, Probe: "SELECT jti, expires_at FROM periscope.delegated_jwt_replays LIMIT 0"},
		{Name: "final viewer facts", Engine: EngineClickHouse, Probe: "SELECT tenant_id, cluster_id, session_id, source_started_at_ms, source_ended_at_ms FROM periscope.viewer_sessions_final_v LIMIT 0", IntroducedIn: "v0.3.13"},
		{Name: "dimensioned API usage", Engine: EngineClickHouse, Probe: "SELECT tenant_id, auth_type, operation_type, service, llm_model, llm_provider, requests FROM periscope.api_usage_5m_v LIMIT 0"},
	},
	"periscope-metering": {
		{Name: "subsecond viewer lifecycle", Engine: EngineClickHouse, Probe: "SELECT tenant_id, last_connected_at_ms, last_disconnected_at_ms FROM periscope.viewer_sessions_current LIMIT 0", IntroducedIn: "v0.3.14"},
		{Name: "metering source cursor", Engine: EnginePostgres, Probe: "SELECT source_id, tenant_id, last_processed_at FROM periscope.billing_cursors LIMIT 0"},
		{Name: "reservation idempotency", Engine: EnginePostgres, Probe: "SELECT source_id, tenant_id, cluster_id, last_sequence FROM periscope.metering_reservation_keys LIMIT 0"},
		{Name: "final viewer billing facts", Engine: EngineClickHouse, Probe: "SELECT tenant_id, cluster_id, session_id, source_started_at_ms, source_ended_at_ms FROM periscope.viewer_sessions_final_v LIMIT 0", IntroducedIn: "v0.3.13"},
		{Name: "dimensioned API billing facts", Engine: EngineClickHouse, Probe: "SELECT tenant_id, auth_type, operation_type, service, llm_model, llm_provider, requests FROM periscope.api_usage_5m_v LIMIT 0"},
	},
	"purser": {
		{Name: "dimensioned usage", Engine: EnginePostgres, Probe: "SELECT tenant_id, source_id, usage_type, usage_value, dimensions, dimension_key FROM purser.usage_records LIMIT 0"},
		{Name: "provider webhook leasing", Engine: EnginePostgres, Probe: "SELECT provider, event_key, status, claimed_at, lease_token FROM purser.provider_webhook_inbox LIMIT 0"},
		{Name: "native settlement valuation", Engine: EnginePostgres, Probe: "SELECT tenant_id, settlement_currency, settled_amount_cents, settled_eur_cents, fee_eur_cents, net_eur_cents, valuation_units_per_eur, valuation_reference_date, valuation_source, last_error_code FROM purser.provider_settlements LIMIT 0", IntroducedIn: "v0.3.15"},
		{Name: "billing recovery inventory", Engine: EnginePostgres, Probe: "SELECT id, tenant_id FROM purser.billing_recovery_failures LIMIT 0", IntroducedIn: "v0.3.15"},
		{Name: "payment-owned webhook recovery", Engine: EnginePostgres, Probe: "SELECT tenant_id, provider_payment_id, last_error_code FROM purser.provider_webhook_inbox LIMIT 0", IntroducedIn: "v0.3.15"},
	},
	"quartermaster": {
		{Name: "node bandwidth capacity", Engine: EnginePostgres, Probe: "SELECT node_id, egress_budget_bytes_per_sec, ingress_budget_bytes_per_sec, revision, updated_by, updated_at FROM quartermaster.infrastructure_node_capacity LIMIT 0", IntroducedIn: "v0.3.16"},
		{Name: "manifest registry ownership", Engine: EnginePostgres, Probe: "SELECT registration_source, registry_owner FROM quartermaster.service_instances LIMIT 0", IntroducedIn: "v0.3.15"},
		{Name: "media capacity consent", Engine: EnginePostgres, Probe: "SELECT media_consent_revision, media_allow_ingest, media_allow_serve, media_allow_external_source FROM quartermaster.infrastructure_clusters LIMIT 0"},
		{Name: "media capacity consent receipts", Engine: EnginePostgres, Probe: "SELECT tenant_id, cluster_record_id, cluster_id, revision, request_sha256, review_digest FROM quartermaster.media_capacity_consent_changes LIMIT 0"},
		{Name: "service cluster assignments", Engine: EnginePostgres, Probe: "SELECT service_instance_id, cluster_id, source, is_active FROM quartermaster.service_cluster_assignments LIMIT 0"},
		{Name: "tenant provisioning idempotency", Engine: EnginePostgres, Probe: "SELECT alias, tenant_id, updated_at FROM quartermaster.bootstrap_tenant_aliases LIMIT 0"},
	},
	"skipper": {
		{Name: "knowledge vectors", Engine: EnginePostgres, Probe: "SELECT tenant_id, source_url, chunk_text, embedding FROM skipper.skipper_knowledge LIMIT 0"},
		{Name: "usage publication", Engine: EnginePostgres, Probe: "SELECT tenant_id, event_type, created_at, claimed_at, published_at FROM skipper.skipper_usage LIMIT 0"},
	},
}

// CapabilitiesFor returns a copy of the executable requirements declared by a
// deploy binary for one engine.
func CapabilitiesFor(service string, engine Engine) []Capability {
	var out []Capability
	for _, capability := range capabilityCatalog[service] {
		if capability.Engine == engine {
			out = append(out, capability)
		}
	}
	return out
}

// CapabilityServices returns the stable set of binaries with executable
// database requirements. It is used by completeness tests and operator tools.
func CapabilityServices() []string {
	services := make([]string, 0, len(capabilityCatalog))
	for service := range capabilityCatalog {
		services = append(services, service)
	}
	sort.Strings(services)
	return services
}

// VerifyCapabilities executes every read-only probe through the same runtime
// database handle the binary will use.
func VerifyCapabilities(ctx context.Context, service string, engine Engine, query func(context.Context, string) error) error {
	for _, capability := range CapabilitiesFor(service, engine) {
		if err := query(ctx, capability.Probe); err != nil {
			capabilityErr := &CapabilityError{Service: service, Capability: capability.Name, Engine: engine, Err: err}
			ObserveDatabaseError(service, engine, capabilityErr, false)
			return capabilityErr
		}
	}
	return nil
}

// VerifyPostgresCapabilities checks every PostgreSQL probe of service in one statement, so a binary whose database is
// a WAN round trip away pays one round trip for the check instead of one per capability. Each probe becomes a
// counted subquery of a UNION ALL, so the engine executes every probe: an executing probe such as an advisory lock
// fails here when the cluster has the feature disabled, and a LIMIT 0 probe still reads nothing. Only when that
// statement fails, and its context has not ended, are the probes run one at a time to name the capability the engine
// does not satisfy.
func VerifyPostgresCapabilities(ctx context.Context, service string, query func(context.Context, string) error) error {
	capabilities := CapabilitiesFor(service, EnginePostgres)
	if len(capabilities) == 0 {
		return nil
	}
	branches := make([]string, len(capabilities))
	for i, capability := range capabilities {
		branches[i] = fmt.Sprintf("(SELECT count(*) FROM (%s) AS capability_%d)", capability.Probe, i)
	}
	err := query(ctx, strings.Join(branches, " UNION ALL "))
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("verify %s postgres capabilities: %w", service, err)
	}
	return VerifyCapabilities(ctx, service, EnginePostgres, query)
}
