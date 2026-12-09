package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// OfflineEffectIntent describes the idempotent stream-offline work that must follow an authoritative
// no-active-session decision. The intent is persisted in the same transaction that draws its source
// revision; no trigger goroutine owns completion.
type OfflineEffectIntent struct {
	DrainPublisher   bool
	DrainRuntimeName string
	SetNodeOffline   bool
	TeardownStream   bool
	BroadcastOffline bool
	DecklogTrigger   []byte
}

// OfflineEffect is one leased durable offline transition.
type OfflineEffect struct {
	DrainPublisher       bool
	DrainDone            bool
	DrainRuntimeName     string
	StateSuperseded      bool
	ID                   int64
	TenantID             string
	InternalName         string
	NodeID               string
	SourceGeneration     string
	SourceRevision       int64
	SetNodeOffline       bool
	SetNodeOfflineDone   bool
	TeardownStream       bool
	TeardownDone         bool
	BroadcastOffline     bool
	BroadcastOfflineDone bool
	DecklogTrigger       []byte
	DecklogDone          bool
	LeaseToken           string
}

// OfflineEffectLegResults records the locally completed legs from one unlocked
// dispatch pass. Teardown and publisher drain complete only on Helmsman's
// generation-correlated post-stop acknowledgement.
type OfflineEffectLegResults struct {
	StateSuperseded      bool
	SetNodeOfflineDone   bool
	BroadcastOfflineDone bool
	DecklogDone          bool
}

type OfflineEffectDeadLetter struct {
	ID             int64
	TenantID       string
	InternalName   string
	SourceRevision int64
	LastError      string
}

func FailExhaustedOfflineEffects(ctx context.Context) ([]OfflineEffectDeadLetter, error) {
	if db == nil {
		return nil, nil
	}
	queries := foghorndb.New(db)
	rows, err := queries.FailExhaustedOfflineEffects(ctx)
	if err != nil {
		return nil, fmt.Errorf("dead-letter exhausted offline effects: %w", err)
	}
	out := make([]OfflineEffectDeadLetter, 0, len(rows))
	for _, row := range rows {
		out = append(out, OfflineEffectDeadLetter{
			ID: row.ID, TenantID: row.TenantID, InternalName: row.StreamInternalName,
			SourceRevision: row.SourceRevision, LastError: row.LastError.String,
		})
	}
	return out, nil
}

// IngestSessionEndEventID returns the request/event id under which Foghorn forwards the end of the
// ingest session a STREAM_END or an owner vanish observed at eventUnixMillis on nodeID closes: the
// latest confirmed session of the stream on that node that started at or before the event. Mist's
// STREAM_END and the end Foghorn infers from the vanish resolve the same session, so Periscope
// dedupes them to one stream_end and one stream_sessions_final row. A session started after the
// event belongs to a later Mist lifetime. ok is false when no confirmed session started on the node
// by then, such as a pulled source.
func IngestSessionEndEventID(ctx context.Context, tenantID, internalName, nodeID string, eventUnixMillis int64) (string, bool, error) {
	if db == nil || eventUnixMillis <= 0 || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(nodeID) == "" {
		return "", false, nil
	}
	sessionID, err := foghorndb.New(db).ResolveEndedIngestSession(ctx, foghorndb.ResolveEndedIngestSessionParams{
		TenantID: tenantID, StreamInternalName: internalName, NodeID: nodeID, EventUnixMillis: eventUnixMillis,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve ended ingest session: %w", err)
	}
	return SessionEndEventID(sessionID), true, nil
}

// SessionEndEventID is the request/event id of the end of ingest session sessionID.
func SessionEndEventID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("frameworks:ingest-session-end:"+sessionID)).String()
}

// platformEndedStreamEnd returns the Decklog payload of an offline effect for an ingest session
// Foghorn ended itself, or nil when the session needs none. A confirmed session wrote stream_start
// through its admission's Decklog event, and with its node lost or its ownership gone no Mist
// STREAM_END may follow, so the effect carries the STREAM_END Foghorn infers for it: the session's
// end id (SessionEndEventID) in request_id and event_id, the end time, and the ended reason. A Mist
// STREAM_END that does arrive for the session resolves the same id, so Periscope keeps one end. A
// session that never confirmed wrote no stream_start and gets no end.
func platformEndedStreamEnd(tenantID, internalName, streamID, nodeID, clusterID, sessionID, projectionState, endedReason string, endedAtMillis int64) ([]byte, error) {
	if projectionState != "active" {
		return nil, nil
	}
	return sessionEndTrigger(tenantID, internalName, streamID, nodeID, clusterID, sessionID, endedReason, endedAtMillis)
}

// sessionEndTrigger encodes the STREAM_END platformEndedStreamEnd describes without reading the
// session's projection state. The publisher admission SQL functions take it prebuilt and store it
// only when the session they end is confirmed.
func sessionEndTrigger(tenantID, internalName, streamID, nodeID, clusterID, sessionID, endedReason string, endedAtMillis int64) ([]byte, error) {
	if sessionID == "" {
		return nil, nil
	}
	endID := SessionEndEventID(sessionID)
	end := &ipcpb.StreamEndTrigger{
		StreamName: "live+" + internalName, NodeId: &nodeID, TriggerUnixMillis: endedAtMillis,
		Inferred: true, EndedReason: endedReason,
	}
	trigger := &ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: nodeID, Timestamp: endedAtMillis / 1000, RequestId: endID, EventId: endID,
		TenantId: &tenantID, TriggerUnixMillis: endedAtMillis,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: end},
	}
	if clusterID != "" {
		trigger.ClusterId = &clusterID
	}
	if streamID != "" {
		trigger.StreamId, end.StreamId = &streamID, &streamID
	}
	return proto.Marshal(trigger)
}

// IsPlatformEndedStreamEnd reports whether trigger is the end platformEndedStreamEnd builds: an
// inferred STREAM_END that already names its session through its end id and ended reason.
func IsPlatformEndedStreamEnd(trigger *ipcpb.MistTrigger) bool {
	end := trigger.GetStreamEnd()
	return end != nil && end.GetInferred() && end.GetEndedReason() != "" && trigger.GetEventId() != ""
}

// OwedPlatformEndedStreamEnd returns the end of a session Foghorn ended itself that effect has not
// yet forwarded, or nil. That end names its own session, so a newer source of the stream does not
// make it stale: it stays owed when every state leg of the effect is superseded.
func OwedPlatformEndedStreamEnd(effect OfflineEffect) *ipcpb.MistTrigger {
	if effect.DecklogDone || len(effect.DecklogTrigger) == 0 {
		return nil
	}
	var trigger ipcpb.MistTrigger
	if err := proto.Unmarshal(effect.DecklogTrigger, &trigger); err != nil || !IsPlatformEndedStreamEnd(&trigger) {
		return nil
	}
	return &trigger
}

// NodeConnectedSince returns when the node's current control connection to this replica began.
func NodeConnectedSince(nodeID string) (time.Time, bool) {
	if registry == nil {
		return time.Time{}, false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	c, ok := registry.conns[strings.TrimSpace(nodeID)]
	if !ok || c == nil || c.registeredAt.IsZero() {
		return time.Time{}, false
	}
	return c.registeredAt, true
}

// EndedNodeIngestSession is the ingest session a node last carried for a stream.
type EndedNodeIngestSession struct {
	SessionID, TenantID, StreamID string
}

// LatestEndedNodeIngestSession returns the latest confirmed ingest session of the stream on nodeID
// that started at or before listedUnixMillis and has ended, provided no session of the stream is
// active anywhere. Node-scoped lookup over Foghorn's own schema: the caller holds only the node's
// stream listing, and the returned row carries the tenant every later step is scoped to.
func LatestEndedNodeIngestSession(ctx context.Context, nodeID, internalName string, listedUnixMillis int64) (EndedNodeIngestSession, bool, error) {
	if db == nil || listedUnixMillis <= 0 || strings.TrimSpace(nodeID) == "" || strings.TrimSpace(internalName) == "" {
		return EndedNodeIngestSession{}, false, nil
	}
	row, err := foghorndb.New(db).LatestEndedNodeIngestSession(ctx, foghorndb.LatestEndedNodeIngestSessionParams{
		NodeID: nodeID, StreamInternalName: internalName, ListedUnixMillis: listedUnixMillis,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return EndedNodeIngestSession{}, false, nil
	}
	if err != nil {
		return EndedNodeIngestSession{}, false, fmt.Errorf("look up node's ended ingest session: %w", err)
	}
	return EndedNodeIngestSession{SessionID: row.ID, TenantID: row.TenantID, StreamID: row.StreamID}, true, nil
}

// ErrOfflineEffectSuperseded means a newer source transition already won the shared revision CAS.
// Routing cleanup is obsolete; a separately owed publisher drain remains mandatory.
var ErrOfflineEffectSuperseded = errors.New("offline effect superseded by newer source revision")

// ErrOfflineEffectDeferred means the claimant lacks the authority an owed part of this effect needs
// (the federation-leader-owned peer broadcast/untrack). The worker releases the lease without a
// failure penalty; the leader replica applies the effect on its own tick.
var ErrOfflineEffectDeferred = errors.New("offline effect deferred to the authoritative replica")

// ReleaseOfflineEffectNotOwner releases a claimed offline effect without a failure penalty (the
// mirror of ReleaseAdmissionEffectNotOwner).
func ReleaseOfflineEffectNotOwner(ctx context.Context, effect OfflineEffect, authorityInstance string) error {
	if db == nil || effect.ID <= 0 || effect.LeaseToken == "" {
		return nil
	}
	err := foghorndb.New(db).ReleaseOfflineEffectNotOwner(ctx, foghorndb.ReleaseOfflineEffectNotOwnerParams{
		EffectID: effect.ID, LeaseToken: effect.LeaseToken, AuthorityInstance: authorityInstance,
	})
	if err != nil {
		return fmt.Errorf("release offline effect to leader: %w", err)
	}
	return nil
}

func enqueueOfflineEffectTx(ctx context.Context, tx *sql.Tx, tenantID, internalName, nodeID, generation string, revision int64, intent OfflineEffectIntent) error {
	if revision <= 0 {
		return fmt.Errorf("enqueue offline effect requires positive source revision")
	}
	if strings.TrimSpace(generation) == "" {
		// There is no correlation key an acknowledgement could safely echo.
		// Other offline legs still apply; runtime teardown is left to Mist's
		// already-empty inventory/restart reconciliation.
		intent.TeardownStream = false
	}
	if intent.DrainPublisher {
		if _, err := uuid.Parse(generation); err != nil || strings.TrimSpace(nodeID) == "" {
			return errors.New("publisher drain requires a node and source generation")
		}
		if binding, ok := streamident.ParseRuntimeBinding(intent.DrainRuntimeName); ok {
			if binding.Role != streamident.RuntimePublisher || binding.InternalName != internalName || binding.ExecutionID != generation {
				return errors.New("publisher drain runtime differs from its generation")
			}
		} else if intent.DrainRuntimeName != "live+"+internalName {
			return errors.New("publisher drain requires its exact runtime binding")
		}
	}
	err := foghorndb.New(tx).EnqueueOfflineEffect(ctx, foghorndb.EnqueueOfflineEffectParams{
		DrainPublisher: intent.DrainPublisher, DrainRuntimeName: intent.DrainRuntimeName,
		TenantID: tenantID, StreamInternalName: internalName, SourceNodeID: nodeID,
		SourceGeneration: generation, SourceRevision: revision, SetNodeOffline: intent.SetNodeOffline,
		TeardownStream: intent.TeardownStream, BroadcastOffline: intent.BroadcastOffline, DecklogTrigger: intent.DecklogTrigger,
	})
	if err != nil {
		return fmt.Errorf("enqueue offline effect: %w", err)
	}
	return nil
}

// ClaimOfflineEffects leases due transitions across HA replicas. A worker that dies loses only its
// lease; the row remains pending and another worker retries every idempotent effect. Cell-scoped
// administrative scan over Foghorn's own schema (the tenant-filter rule's documented exception):
// the outbox drains every tenant's due transitions in one pass, and each claimed row carries its
// tenant_id, which scopes the advisory lock and every effect applied under it.
func ClaimOfflineEffects(ctx context.Context, limit int, lease time.Duration, instanceID string) ([]OfflineEffect, error) {
	if db == nil || limit <= 0 {
		return nil, nil
	}
	if lease <= 0 {
		lease = 30 * time.Second
	}
	rows, err := foghorndb.New(db).ClaimOfflineEffects(ctx, foghorndb.ClaimOfflineEffectsParams{
		InstanceID: sql.NullString{String: instanceID, Valid: instanceID != ""}, LeaseMs: lease.Milliseconds(), RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("claim offline effects: %w", err)
	}
	out := make([]OfflineEffect, 0, len(rows))
	for _, row := range rows {
		out = append(out, OfflineEffect{
			DrainPublisher: row.DrainPublisher, DrainDone: row.DrainDone, DrainRuntimeName: row.DrainRuntimeName, StateSuperseded: row.StateSuperseded,
			ID: row.ID, TenantID: row.TenantID, InternalName: row.StreamInternalName, NodeID: row.SourceNodeID,
			SourceGeneration: row.SourceGeneration, SourceRevision: row.SourceRevision,
			SetNodeOffline: row.SetNodeOffline, SetNodeOfflineDone: row.SetNodeOfflineDone,
			TeardownStream: row.TeardownStream, TeardownDone: row.TeardownDone,
			BroadcastOffline: row.BroadcastOffline, BroadcastOfflineDone: row.BroadcastOfflineDone,
			DecklogTrigger: row.DecklogTrigger, DecklogDone: row.DecklogDone, LeaseToken: row.LeaseToken,
		})
	}
	return out, nil
}

type offlineLegFlags struct {
	nodeOffline, teardown, broadcast, decklog, drain, stateSuperseded bool
}

func (f offlineLegFlags) allDone(effect OfflineEffect) bool {
	return (!effect.SetNodeOffline || f.nodeOffline) &&
		(!effect.TeardownStream || f.teardown) &&
		(!effect.BroadcastOffline || f.broadcast) &&
		(len(effect.DecklogTrigger) == 0 || f.decklog) && (!effect.DrainPublisher || f.drain)
}

func readOfflineLegsLocked(ctx context.Context, tx *sql.Tx, effect OfflineEffect) (offlineLegFlags, error) {
	row, err := foghorndb.New(tx).ReadOfflineEffectLegsLocked(ctx, foghorndb.ReadOfflineEffectLegsLockedParams{
		EffectID: effect.ID, LeaseToken: effect.LeaseToken,
	})
	return offlineLegFlags{
		nodeOffline: row.SetNodeOfflineDone, teardown: row.TeardownDone,
		broadcast: row.BroadcastOfflineDone, decklog: row.DecklogDone, drain: row.DrainDone, stateSuperseded: row.StateSuperseded,
	}, err
}

func settleOfflineEffectLocked(ctx context.Context, tx *sql.Tx, effect OfflineEffect, flags offlineLegFlags, releaseLease bool) (bool, error) {
	n, err := foghorndb.New(tx).SettleOfflineEffect(ctx, foghorndb.SettleOfflineEffectParams{
		DrainDone: flags.drain, StateSuperseded: flags.stateSuperseded,
		SetNodeOfflineDone: flags.nodeOffline, TeardownDone: flags.teardown,
		BroadcastOfflineDone: flags.broadcast, DecklogDone: flags.decklog,
		ReleaseLease: releaseLease, EffectID: effect.ID, LeaseToken: effect.LeaseToken,
	})
	if err != nil {
		return false, fmt.Errorf("settle offline effect legs: %w", err)
	}
	return flags.allDone(effect) && n == 1, nil
}

// ApplyClaimedOfflineEffect uses the same three-phase pattern as admission
// effects: verify authority under the stream lock, perform network I/O without
// locks, then merge acknowledgements and completed local legs under the lock.
// This prevents a slow Helmsman call from blocking a reconnect and ensures an
// acknowledgement wait re-dispatches only unfinished stop legs.
func ApplyClaimedOfflineEffect(ctx context.Context, effect OfflineEffect, apply func(context.Context, OfflineEffect) (OfflineEffectLegResults, error)) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("apply offline effect: no database configured")
	}
	if effect.ID <= 0 || effect.TenantID == "" || effect.InternalName == "" || effect.LeaseToken == "" {
		return false, fmt.Errorf("apply offline effect missing identity")
	}
	var (
		authorityStop    bool
		authorityOutcome bool
	)
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		authorityStop, authorityOutcome = false, false
		qtx := foghorndb.New(tx)
		if lockErr := qtx.AcquireDVRStartLock(ctx, ingestStreamAdvisoryLockKey(effect.TenantID, effect.InternalName)); lockErr != nil {
			return fmt.Errorf("lock offline effect stream: %w", lockErr)
		}
		flags, readErr := readOfflineLegsLocked(ctx, tx, effect)
		if errors.Is(readErr, sql.ErrNoRows) {
			authorityStop = true
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("lock offline effect lease: %w", readErr)
		}
		effect.SetNodeOfflineDone = flags.nodeOffline
		effect.TeardownDone = flags.teardown
		effect.BroadcastOfflineDone = flags.broadcast
		effect.DecklogDone = flags.decklog
		effect.DrainDone = flags.drain
		effect.StateSuperseded = flags.stateSuperseded
		active, probeErr := qtx.HasActiveIngestSession(ctx, foghorndb.HasActiveIngestSessionParams{TenantID: effect.TenantID, StreamInternalName: effect.InternalName})
		if probeErr != nil {
			return fmt.Errorf("recheck offline effect authority: %w", probeErr)
		}
		if active || flags.stateSuperseded {
			// A newer source supersedes the state legs, but neither an owed publisher drain nor the
			// owed end of a session Foghorn ended itself.
			if (effect.DrainPublisher && !flags.drain) || OwedPlatformEndedStreamEnd(effect) != nil {
				effect.StateSuperseded = true
				return nil
			}
			n, updateErr := qtx.SupersedeOfflineEffect(ctx, foghorndb.SupersedeOfflineEffectParams{EffectID: effect.ID, LeaseToken: effect.LeaseToken})
			if updateErr != nil {
				return fmt.Errorf("supersede offline effect: %w", updateErr)
			}
			authorityStop, authorityOutcome = true, n == 1
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if authorityStop {
		return authorityOutcome, nil
	}
	if apply == nil {
		return false, errors.New("apply offline effect callback is nil")
	}

	legs, applyErr := apply(ctx, effect)

	var (
		settleNoRows     bool
		settleSuperseded bool
		settleOutcome    bool
	)
	err = database.WithRetryablePostgresTx(ctx, db, nil, func(tx3 *sql.Tx) error {
		settleNoRows, settleSuperseded, settleOutcome = false, false, false
		qtx3 := foghorndb.New(tx3)
		if lockErr := qtx3.AcquireDVRStartLock(ctx, ingestStreamAdvisoryLockKey(effect.TenantID, effect.InternalName)); lockErr != nil {
			return fmt.Errorf("lock offline effect stream for settle: %w", lockErr)
		}
		current, readErr := readOfflineLegsLocked(ctx, tx3, effect)
		if errors.Is(readErr, sql.ErrNoRows) {
			settleNoRows = true
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("re-read offline effect legs: %w", readErr)
		}
		active, probeErr := qtx3.HasActiveIngestSession(ctx, foghorndb.HasActiveIngestSessionParams{TenantID: effect.TenantID, StreamInternalName: effect.InternalName})
		if probeErr != nil {
			return fmt.Errorf("recheck offline effect authority for settle: %w", probeErr)
		}
		// The end of a session Foghorn ended itself stays owed until Decklog took it.
		owedEnd := !current.decklog && !legs.DecklogDone && OwedPlatformEndedStreamEnd(effect) != nil
		superseded := active || current.stateSuperseded || legs.StateSuperseded || errors.Is(applyErr, ErrOfflineEffectSuperseded)
		if superseded && !effect.DrainPublisher && !owedEnd {
			n, updateErr := qtx3.SupersedeOfflineEffect(ctx, foghorndb.SupersedeOfflineEffectParams{EffectID: effect.ID, LeaseToken: effect.LeaseToken})
			if updateErr != nil {
				return fmt.Errorf("supersede offline effect after dispatch: %w", updateErr)
			}
			settleSuperseded, settleOutcome = true, n == 1
			return nil
		}
		if superseded || effect.StateSuperseded {
			current.stateSuperseded = true
			current.nodeOffline, current.teardown, current.broadcast = true, true, true
			current.decklog = current.decklog || !owedEnd
		}
		current.nodeOffline = current.nodeOffline || legs.SetNodeOfflineDone
		current.broadcast = current.broadcast || legs.BroadcastOfflineDone
		current.decklog = current.decklog || legs.DecklogDone
		completed, settleErr := settleOfflineEffectLocked(ctx, tx3, effect, current, applyErr == nil)
		if settleErr != nil {
			return settleErr
		}
		settleOutcome = completed
		return nil
	})
	if err != nil {
		return false, errors.Join(applyErr, err)
	}
	if settleSuperseded {
		return settleOutcome, nil
	}
	if settleNoRows || applyErr != nil {
		return false, applyErr
	}
	return settleOutcome, nil
}

// offlineAcknowledgementTenant resolves old edge replies using their authenticated
// node and immutable generation. Ambiguous identities cannot authorize any mutation.
func offlineAcknowledgementTenant(ctx context.Context, nodeID, sourceGeneration string) (string, error) {
	if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
		return tenantID, nil
	}
	tenants, err := foghorndb.New(db).ListOfflineAcknowledgementTenants(ctx, foghorndb.ListOfflineAcknowledgementTenantsParams{SourceNodeID: nodeID, SourceGeneration: sourceGeneration})
	if err != nil {
		return "", fmt.Errorf("resolve offline acknowledgement tenant: %w", err)
	}
	if len(tenants) > 1 {
		return "", errors.New("offline acknowledgement identity has multiple tenants")
	}
	if len(tenants) == 0 {
		return "", nil
	}
	return tenants[0], nil
}

// MarkOfflinePublisherDrainDone accepts an acknowledgement only for the authenticated
// node and the retired publisher generation. A replacement publisher cannot settle it.
func MarkOfflinePublisherDrainDone(ctx context.Context, nodeID, sourceGeneration string) error {
	if db == nil {
		return nil
	}
	if strings.TrimSpace(nodeID) == "" || strings.TrimSpace(sourceGeneration) == "" {
		return errors.New("mark publisher drain requires node and source generation")
	}
	tenantID, tenantErr := offlineAcknowledgementTenant(ctx, nodeID, sourceGeneration)
	if tenantErr != nil || tenantID == "" {
		return tenantErr
	}
	_, err := foghorndb.New(db).MarkOfflinePublisherDrainDone(ctx, foghorndb.MarkOfflinePublisherDrainDoneParams{
		TenantID: tenantID, SourceNodeID: nodeID, SourceGeneration: sourceGeneration,
	})
	if err != nil {
		return fmt.Errorf("mark publisher drain done: %w", err)
	}
	return nil
}

// MarkOfflineTeardownDone records Helmsman's post-stop PushList convergence
// proof. The authenticated node identity and exact source generation prevent a
// stale or cross-node acknowledgement from completing another teardown.
func MarkOfflineTeardownDone(ctx context.Context, nodeID, sourceGeneration string) error {
	if db == nil {
		return nil
	}
	if strings.TrimSpace(nodeID) == "" || strings.TrimSpace(sourceGeneration) == "" {
		return errors.New("mark offline teardown requires node and source generation")
	}
	tenantID, tenantErr := offlineAcknowledgementTenant(ctx, nodeID, sourceGeneration)
	if tenantErr != nil || tenantID == "" {
		return tenantErr
	}
	queries := foghorndb.New(db)
	revived, err := queries.ReviveFailedOfflineTeardownDone(ctx, foghorndb.ReviveFailedOfflineTeardownDoneParams{
		TenantID: tenantID, SourceNodeID: nodeID, SourceGeneration: sourceGeneration,
	})
	if err != nil {
		return fmt.Errorf("revive failed offline teardown: %w", err)
	}
	if revived > 0 {
		ObserveOfflineEffectDeadLetter("revived")
	}
	_, err = queries.MarkOfflineTeardownDone(ctx, foghorndb.MarkOfflineTeardownDoneParams{
		TenantID: tenantID, SourceNodeID: nodeID, SourceGeneration: sourceGeneration,
	})
	if err != nil {
		return fmt.Errorf("mark offline teardown done: %w", err)
	}
	return nil
}

// FailOfflineEffect releases a failed lease with bounded exponential backoff.
func FailOfflineEffect(ctx context.Context, effect OfflineEffect, cause error) error {
	if db == nil || effect.ID <= 0 || effect.LeaseToken == "" {
		return nil
	}
	message := "offline effect failed"
	if cause != nil {
		message = cause.Error()
	}
	err := foghorndb.New(db).FailOfflineEffect(ctx, foghorndb.FailOfflineEffectParams{
		EffectID: effect.ID, LeaseToken: effect.LeaseToken, ErrorMessage: message,
	})
	if err != nil {
		return fmt.Errorf("release failed offline effect: %w", err)
	}
	return nil
}

// PurgeTerminalOfflineEffects deletes applied/superseded offline transitions older than the
// retention window; the pending set is the working state, terminal rows are only diagnostics.
func PurgeTerminalOfflineEffects(ctx context.Context, olderThan time.Duration) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if olderThan <= 0 {
		olderThan = 24 * time.Hour
	}
	n, err := foghorndb.New(db).PurgeTerminalOfflineEffects(ctx, olderThan.Milliseconds())
	if err != nil {
		return 0, fmt.Errorf("purge terminal offline effects: %w", err)
	}
	return n, nil
}
