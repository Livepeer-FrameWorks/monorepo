package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// ============================================================================
// UNIFIED ARTIFACT REPOSITORIES
// ============================================================================
// These repositories work with the new unified artifact model:
//   - foghorn.artifacts      = lifecycle state (1 row per artifact)
//   - foghorn.artifact_nodes = warm storage distribution (N rows per artifact)
//
// Business metadata (tenant_id, user_id, stream_id) is in Commodore.
// See: docs/architecture/clips-dvr.md
// ============================================================================

// clipRepositoryDB implements state.ClipRepository using foghorn.artifacts
type clipRepositoryDB struct{}

func NewClipRepository() state.ClipRepository { return &clipRepositoryDB{} }

func (r *clipRepositoryDB) ListActiveClips(ctx context.Context) ([]state.ClipRecord, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListActiveClips(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]state.ClipRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, state.ClipRecord{
			ClipHash: row.ArtifactHash, TenantID: row.TenantID, InternalName: row.StreamInternalName,
			NodeID: row.NodeID, Status: row.Status.String, StoragePath: row.FilePath,
			SizeBytes: row.SizeBytes, StorageLocation: row.StorageLocation,
		})
	}
	return out, nil
}

func (r *clipRepositoryDB) ResolveInternalNameByRequestID(ctx context.Context, requestID string) (string, error) {
	if db == nil {
		return "", sql.ErrConnDone
	}
	internalName, err := foghorndb.New(db).ResolveClipInternalNameByRequestID(ctx, sql.NullString{String: requestID, Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return internalName, err
}

// NeedsDtshSync returns true if the clip is synced to S3 but .dtsh wasn't included
func (r *clipRepositoryDB) NeedsDtshSync(ctx context.Context, clipHash string) bool {
	if db == nil {
		return false
	}
	needsSync, err := foghorndb.New(backgroundDB()).ClipNeedsDtshSync(ctx, clipHash)
	if err != nil {
		return false
	}
	return needsSync
}

// dvrRepositoryDB implements state.DVRRepository using foghorn.artifacts
type dvrRepositoryDB struct{}

func NewDVRRepository() state.DVRRepository { return &dvrRepositoryDB{} }

func (r *dvrRepositoryDB) ListAllDVR(ctx context.Context) ([]state.DVRRecord, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListAllDVR(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]state.DVRRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, state.DVRRecord{
			Hash: row.ArtifactHash, TenantID: row.TenantID, InternalName: row.StreamInternalName,
			StorageNodeID: row.NodeID, SourceURL: row.BaseUrl, Status: row.Status.String,
			DurationSec: row.DurationSeconds, SizeBytes: row.SizeBytes, ManifestPath: row.ManifestPath,
		})
	}
	return out, nil
}

func (r *dvrRepositoryDB) ResolveInternalNameByHash(ctx context.Context, dvrHash string) (string, error) {
	if db == nil {
		return "", sql.ErrConnDone
	}
	internalName, err := foghorndb.New(db).ResolveDVRInternalNameByHash(ctx, dvrHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return internalName, err
}

// UpdateDVRProgressByHash applies a storage-node progress report. It NEVER persists a node-supplied
// status: the ONLY status write is the canonical first-edge promotion requested/starting -> recording,
// which also enqueues the durable STATUS_RECORDING lifecycle event exactly once (first edge only), so
// the recording is recoverable in analytics even when StartDVR's STARTED event was lost. Every other
// report is a pure metrics update. Two guards fail closed:
//   - a report for a terminal/finalizing row is a no-op (a late/racing progress tick can never overwrite
//     a terminal or 'finalizing' status, which would strand a finalizing DVR);
//   - a report from any node other than the one this DVR was dispatched to (dvr_start_dispatch.node_id)
//     is rejected without mutating — only the recording origin may advance this row.
//
// It returns (applied, currentStatus, err). applied is true ONLY for an accepted active transition —
// the first-edge promotion into 'recording' or a continued-recording metrics update; it is false for a
// terminal/finalizing no-op and for a missing row. currentStatus is the row's status AFTER this call
// ('recording' when applied; the terminal/finalizing status on a no-op; "" for a missing row). Callers
// mirror stream-instance state / node presence only when applied, so a late report can never resurrect
// a terminal recording in a downstream sink.
//
// The nodeID argument is the authenticated reporting node bound to the connection; `status` is advisory
// and intentionally never written.
func (r *dvrRepositoryDB) UpdateDVRProgressByHash(ctx context.Context, dvrHash string, status string, sizeBytes int64, segmentCount uint32, nodeID string) (bool, string, error) {
	if db == nil {
		return false, "", sql.ErrConnDone
	}
	var applied bool
	var currentStatus string
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		applied, currentStatus = false, ""
		qtx := foghorndb.New(tx)
		// Lock the row and read its prior status, identity, and the durable dispatch owner node
		// (dvr_start_dispatch.node_id, persisted at StartDVR and retained through finalize) transactionally
		// with the mutation below.
		row, err := qtx.LockDVRProgressArtifact(ctx, dvrHash)
		if errors.Is(err, sql.ErrNoRows) {
			// Row missing: nothing to promote, nothing to emit, nothing applied.
			return nil
		}
		if err != nil {
			return err
		}
		prevStatus := row.Status.String
		tenantID := row.TenantID
		streamID := row.StreamID
		internalName := row.StreamInternalName
		dispatchNode := row.DispatchNode
		if !dvrWriterReportMatches(ctx, row.SourceRuntimeName) {
			return errStaleDVRWriter
		}
		if row.DispatchState == "source_handoff_pending" && status != "recording" {
			currentStatus = prevStatus
			return nil
		}

		// A report for a terminal/finalizing row is a no-op: progress must never overwrite a terminal or
		// 'finalizing' status. applied=false so callers leave downstream sinks untouched; the current
		// (unchanged) status is returned so callers can distinguish it from an accepted transition.
		if prevStatus != "requested" && prevStatus != "starting" && prevStatus != "recording" {
			currentStatus = prevStatus
			return nil
		}

		// Bind the report to the dispatched recording node. A progress report from any other node (or an
		// active row with no dispatch owner) is rejected without mutating.
		if dispatchNode == "" || dispatchNode != nodeID {
			return fmt.Errorf("dvr progress for %s rejected: reporting node %q is not the dispatched recording node %q", dvrHash, nodeID, dispatchNode)
		}

		firstEdge := prevStatus == "requested" || prevStatus == "starting"
		// Startup heartbeats are not proof that Mist accepted the recording push.
		// Promote only after owner confirmation or an observed media segment.
		if firstEdge && status != "recording" && segmentCount == 0 {
			currentStatus = prevStatus
			return nil
		}
		// Metrics update + canonical first-edge promotion. size_bytes grows monotonically (GREATEST); status
		// only ever advances requested/starting -> recording, never to a node-supplied value.
		if err = qtx.RecordDVRProgress(ctx, foghorndb.RecordDVRProgressParams{ArtifactHash: dvrHash, SizeBytes: sizeBytes}); err != nil {
			return err
		}

		if firstEdge {
			data := &ipcpb.DVRLifecycleData{
				Status:  ipcpb.DVRLifecycleData_STATUS_RECORDING,
				DvrHash: dvrHash,
			}
			// tenant_id is NOT NULL on the row; the outbox rejects a tenant-less lifecycle event, so an
			// unexpectedly empty tenant rolls the whole transaction back (fail closed).
			if tenantID != "" {
				data.TenantId = &tenantID
			}
			if streamID != "" {
				data.StreamId = &streamID
			}
			if internalName != "" {
				data.StreamInternalName = &internalName
			}
			if nodeID != "" {
				data.NodeId = &nodeID
			}
			sc := int32(segmentCount)
			data.SegmentCount = &sc
			if sizeBytes > 0 {
				sz := uint64(sizeBytes)
				data.SizeBytes = &sz
			}
			// The first confirmed capture is recording.started; its legacy row shares the event ID.
			started := &publicv1.RecordingStarted{Artifact: artifactoutbox.RecordingArtifact(dvrHash, streamID)}
			if enqErr := artifactoutbox.EnqueueDVRTransitionTx(ctx, tx, data, started); enqErr != nil {
				return enqErr
			}
		}
		// Accepted active transition: the row is now 'recording'.
		applied, currentStatus = true, "recording"
		return nil
	})
	if err != nil {
		return false, "", err
	}
	return applied, currentStatus, nil
}

func (r *dvrRepositoryDB) UpdateDVRCompletionByHash(ctx context.Context, dvrHash string, finalStatus string, durationSeconds int64, sizeBytes int64, manifestPath string, errorMsg string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	// Completion may legitimately race FinalizeDVR. Only overwrite when the
	// row is still pre-terminal; FinalizeDVR's transition to a terminal
	// status wins if it lands first.
	return foghorndb.New(db).RecordDVRCompletion(ctx, foghorndb.RecordDVRCompletionParams{
		Status: finalStatus, DurationSeconds: durationSeconds,
		SizeBytes: sizeBytes, ManifestPath: manifestPath,
		ErrorMessage: errorMsg, ArtifactHash: dvrHash,
	})
}

// ============================================================================
// NODE REPOSITORY
// ============================================================================

type nodeRepositoryDB struct{}

func NewNodeRepository() state.NodeRepository { return &nodeRepositoryDB{} }

func (r *nodeRepositoryDB) ListAllNodes(ctx context.Context) ([]state.NodeRecord, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListAllNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]state.NodeRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, state.NodeRecord{NodeID: row.NodeID, BaseURL: row.BaseUrl, OutputsJSON: string(row.Outputs), LastUpdated: row.LastUpdated.Time})
	}
	return out, nil
}

func (r *nodeRepositoryDB) ListNodeMaintenance(ctx context.Context) ([]state.NodeMaintenanceRecord, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := foghorndb.New(db).ListNodeMaintenance(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]state.NodeMaintenanceRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, state.NodeMaintenanceRecord{
			NodeID: row.NodeID, Mode: state.NodeOperationalMode(row.Mode), SetAt: row.SetAt.Time, SetBy: row.SetBy, Version: row.ModeVersion,
		})
	}
	return out, nil
}

func (r *nodeRepositoryDB) UpsertNodeOutputs(ctx context.Context, nodeID string, baseURL string, outputsJSON string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	return foghorndb.New(db).UpsertNodeOutputs(ctx, foghorndb.UpsertNodeOutputsParams{
		NodeID: nodeID, BaseUrl: baseURL, Outputs: json.RawMessage(outputsJSON),
	})
}

func (r *nodeRepositoryDB) DeleteNodeOutputs(ctx context.Context, nodeID string) error {
	if db == nil {
		return nil
	}
	return foghorndb.New(db).DeleteNodeOutputs(ctx, nodeID)
}

func (r *nodeRepositoryDB) UpsertNodeLifecycles(ctx context.Context, updates []*ipcpb.NodeLifecycleUpdate) error {
	if db == nil {
		return sql.ErrConnDone
	}
	if len(updates) == 0 {
		return nil
	}

	deduped := dedupeNodeLifecycleUpdates(updates)
	nodeIDs := make([]string, 0, len(deduped))
	lifecycles := make([]string, 0, len(deduped))
	for _, update := range deduped {
		b, err := json.Marshal(update)
		if err != nil {
			return err
		}
		nodeIDs = append(nodeIDs, update.GetNodeId())
		lifecycles = append(lifecycles, string(b))
	}
	if len(nodeIDs) == 0 {
		return nil
	}

	return foghorndb.New(db).UpsertNodeLifecycles(ctx, foghorndb.UpsertNodeLifecyclesParams{
		NodeIds: nodeIDs, Lifecycles: lifecycles,
	})
}

func (r *nodeRepositoryDB) UpsertNodeComponents(ctx context.Context, updates []*ipcpb.NodeLifecycleUpdate) error {
	if db == nil {
		return sql.ErrConnDone
	}
	entries := dedupeNodeComponentUpdates(updates)
	nodeIDs := make([]string, 0, len(entries))
	components := make([]string, 0, len(entries))
	versions := make([]string, 0, len(entries))
	for _, entry := range entries {
		nodeIDs = append(nodeIDs, entry.nodeID)
		components = append(components, entry.component)
		versions = append(versions, entry.version)
	}
	if len(nodeIDs) == 0 {
		return nil
	}
	return foghorndb.New(db).UpsertNodeComponents(ctx, foghorndb.UpsertNodeComponentsParams{
		NodeIds: nodeIDs, Components: components, Versions: versions,
	})
}

func dedupeNodeLifecycleUpdates(updates []*ipcpb.NodeLifecycleUpdate) []*ipcpb.NodeLifecycleUpdate {
	order := make([]string, 0, len(updates))
	byNode := make(map[string]*ipcpb.NodeLifecycleUpdate, len(updates))
	for _, update := range updates {
		if update == nil || update.GetNodeId() == "" {
			continue
		}
		nodeID := update.GetNodeId()
		if _, seen := byNode[nodeID]; !seen {
			order = append(order, nodeID)
		}
		byNode[nodeID] = update
	}
	out := make([]*ipcpb.NodeLifecycleUpdate, 0, len(order))
	for _, nodeID := range order {
		out = append(out, byNode[nodeID])
	}
	return out
}

type nodeComponentUpdate struct {
	nodeID    string
	component string
	version   string
}

func dedupeNodeComponentUpdates(updates []*ipcpb.NodeLifecycleUpdate) []nodeComponentUpdate {
	order := make([]string, 0)
	byKey := make(map[string]nodeComponentUpdate)
	for _, update := range updates {
		if update == nil || update.GetNodeId() == "" {
			continue
		}
		nodeID := update.GetNodeId()
		for _, component := range update.GetComponentVersions() {
			if component == nil || component.GetComponent() == "" {
				continue
			}
			key := nodeID + "\x00" + component.GetComponent()
			if _, seen := byKey[key]; !seen {
				order = append(order, key)
			}
			byKey[key] = nodeComponentUpdate{
				nodeID:    nodeID,
				component: component.GetComponent(),
				version:   component.GetVersion(),
			}
		}
	}
	out := make([]nodeComponentUpdate, 0, len(order))
	for _, key := range order {
		out = append(out, byKey[key])
	}
	return out
}

func (r *nodeRepositoryDB) UpsertNodeMaintenance(ctx context.Context, nodeID string, mode state.NodeOperationalMode, setBy string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	return foghorndb.New(db).UpsertNodeMaintenance(ctx, foghorndb.UpsertNodeMaintenanceParams{
		NodeID: nodeID, Mode: string(mode), SetBy: setBy,
	})
}

// SetNodeMaintenanceIfOwned saves the update flow's mode over readVersion. A
// node without a saved mode is read at version 0, as is one an older replica
// saved.
func (r *nodeRepositoryDB) SetNodeMaintenanceIfOwned(ctx context.Context, nodeID string, mode state.NodeOperationalMode, setBy string, readVersion int64) (int64, bool, error) {
	if db == nil {
		return 0, false, sql.ErrConnDone
	}
	q := foghorndb.New(db)
	if readVersion == 0 {
		version, err := q.InsertNodeMaintenanceIfMissing(ctx, foghorndb.InsertNodeMaintenanceIfMissingParams{NodeID: nodeID, Mode: string(mode), SetBy: setBy})
		if err == nil {
			return version, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	version, err := q.SetNodeMaintenanceIfOwned(ctx, foghorndb.SetNodeMaintenanceIfOwnedParams{
		Mode: string(mode), SetBy: setBy, NodeID: nodeID, ReadVersion: readVersion,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return version, err == nil, err
}

// ============================================================================
// ARTIFACT NODE REPOSITORY (Warm Storage Distribution)
// ============================================================================
// Tracks which nodes have local copies of artifacts (foghorn.artifact_nodes)
// ============================================================================

type artifactRepositoryDB struct{}

func NewArtifactRepository() state.ArtifactRepository { return &artifactRepositoryDB{} }

func (r *artifactRepositoryDB) UpsertArtifacts(ctx context.Context, nodeID string, artifacts []state.ArtifactRecord) error {
	_, err := r.WriteNodeInventory(ctx, nodeID, artifacts)
	return err
}

// WriteNodeInventory persists inventory records for one node in one transaction: the report
// watermark advances, each record's copy is made present (emitting GAINED/UPDATED), and the node's
// stale sweep runs. The records may be the whole snapshot or only the ones that changed since the
// last write. Missing lists the records that could not be made present (no artifact row, or a newer
// node-clock deletion); Stale reports that a newer (fence, seq) report was already applied.
func (r *artifactRepositoryDB) WriteNodeInventory(ctx context.Context, nodeID string, artifacts []state.ArtifactRecord) (state.NodeInventoryWrite, error) {
	if db == nil {
		return state.NodeInventoryWrite{}, sql.ErrConnDone
	}
	if len(artifacts) == 0 {
		return state.NodeInventoryWrite{}, nil
	}

	// Reports from different nodes lock shared artifact rows; a stable row order keeps
	// two transactions from locking the same artifact set in opposite sequences.
	records := sortedArtifactRecords(artifacts)
	result, err := r.upsertArtifacts(ctx, nodeID, records)
	if err != nil || result.Stale {
		return result, err
	}
	raiseArtifactReportStats(ctx, nodeID, records)
	return result, nil
}

// RefreshNodeArtifactPresence refreshes last_seen_at and the inventory capture time for the copies
// an unchanged snapshot still asserts, advances the report watermark, and runs the node's stale
// sweep, in one short transaction. Present counts the refreshed copies; the caller compares it with
// the copies it last made present and writes the snapshot again when one was deleted or orphaned.
func (r *artifactRepositoryDB) RefreshNodeArtifactPresence(ctx context.Context, nodeID string, artifacts []state.ArtifactRecord) (state.NodeInventoryWrite, error) {
	if db == nil {
		return state.NodeInventoryWrite{}, sql.ErrConnDone
	}
	if len(artifacts) == 0 {
		return state.NodeInventoryWrite{}, nil
	}
	records := sortedArtifactRecords(artifacts)
	hashes := make([]string, 0, len(records))
	for _, a := range records {
		hashes = append(hashes, a.ArtifactHash)
	}
	head := records[0]

	var result state.NodeInventoryWrite
	err := withInventoryTx(ctx, nodeID, inventoryDB(), func(tx *sql.Tx) error {
		result = state.NodeInventoryWrite{}
		if stale, gerr := applyRefreshRevisionGuard(ctx, tx, nodeID, head.ReportConnectionFence, head.ReportSeq); gerr != nil {
			return gerr
		} else if stale {
			result.Stale = true
			return errTxRollbackNoop
		}
		qtx := foghorndb.New(tx)
		touched, uerr := qtx.RefreshReportedArtifactNodePresence(ctx, foghorndb.RefreshReportedArtifactNodePresenceParams{
			ReportedAtMs: head.ReportedAtMs, NodeID: nodeID, ArtifactHashes: hashes,
		})
		if uerr != nil {
			return uerr
		}
		result.Present = int(touched)
		return sweepStaleReportedArtifactNodes(ctx, tx, nodeID, head.ReportedAtMs)
	})
	if errors.Is(err, errTxRollbackNoop) {
		return result, nil
	}
	if err != nil {
		return state.NodeInventoryWrite{}, err
	}
	return result, nil
}

// WarmNodeArtifactPresence refreshes last_seen_at and the capture time of the existing copies a
// snapshot asserts, for a node whose snapshot this replica accepted but has not written yet: after a
// failover or reconnect, its full write can wait behind other nodes'. It neither advances the report
// watermark, so the full write of the same report still applies, nor inserts, restores or sweeps
// copies, and it honors the node-clock deletion watermark.
func (r *artifactRepositoryDB) WarmNodeArtifactPresence(ctx context.Context, nodeID string, artifacts []state.ArtifactRecord) (int, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	if len(artifacts) == 0 {
		return 0, nil
	}
	records := sortedArtifactRecords(artifacts)
	hashes := make([]string, 0, len(records))
	for _, a := range records {
		hashes = append(hashes, a.ArtifactHash)
	}
	touched, err := foghorndb.New(inventoryDB()).RefreshReportedArtifactNodePresence(ctx, foghorndb.RefreshReportedArtifactNodePresenceParams{
		ReportedAtMs: records[0].ReportedAtMs, NodeID: nodeID, ArtifactHashes: hashes,
	})
	return int(touched), err
}

// RaiseNodeArtifactStats applies a node's reported access statistics to its artifacts.
func (r *artifactRepositoryDB) RaiseNodeArtifactStats(ctx context.Context, nodeID string, artifacts []state.ArtifactRecord) error {
	if db == nil {
		return sql.ErrConnDone
	}
	if len(artifacts) == 0 {
		return nil
	}
	return raiseArtifactReportStatsErr(ctx, sortedArtifactRecords(artifacts))
}

// ArtifactsNeedingDtshSync returns the reported artifacts whose .dtsh index this cell has not synced
// yet, or holds in an older version than the node reported, although the artifact itself is frozen
// and synced.
func (r *artifactRepositoryDB) ArtifactsNeedingDtshSync(ctx context.Context, reported map[string]*int64) ([]state.DtshSyncNeed, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	if len(reported) == 0 {
		return nil, nil
	}
	hashes := make([]string, 0, len(reported))
	var newest sql.NullInt64
	for hash, version := range reported {
		hashes = append(hashes, hash)
		if v := nullIndexVersion(version); v.Valid && (!newest.Valid || v.Int64 > newest.Int64) {
			newest = v
		}
	}
	slices.Sort(hashes)
	rows, err := foghorndb.New(inventoryDB()).ListArtifactsNeedingDtshSync(ctx, foghorndb.ListArtifactsNeedingDtshSyncParams{
		ArtifactHashes: hashes, NewestVersion: newest,
	})
	if err != nil {
		return nil, err
	}
	out := make([]state.DtshSyncNeed, 0, len(rows))
	for _, row := range rows {
		need := state.DtshSyncNeed{ArtifactHash: row.ArtifactHash, ArtifactType: row.ArtifactType, Replaces: row.DtshSynced}
		if need.Replaces {
			local := nullIndexVersion(reported[row.ArtifactHash])
			if !local.Valid || (row.DtshVersion.Valid && local.Int64 <= row.DtshVersion.Int64) {
				continue
			}
		}
		out = append(out, need)
	}
	return out, nil
}

func sortedArtifactRecords(artifacts []state.ArtifactRecord) []state.ArtifactRecord {
	records := append([]state.ArtifactRecord(nil), artifacts...)
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].ArtifactHash != records[j].ArtifactHash {
			return records[i].ArtifactHash < records[j].ArtifactHash
		}
		return records[i].FilePath < records[j].FilePath
	})
	return records
}

// raiseArtifactReportStats applies report-carried access statistics after the placement
// transaction committed. They feed operator views only, so a failure is logged, not returned.
func raiseArtifactReportStats(ctx context.Context, nodeID string, records []state.ArtifactRecord) {
	if err := raiseArtifactReportStatsErr(ctx, records); err != nil {
		controlLogger().WithError(err).WithField("node_id", nodeID).Warn("Failed to raise reported artifact access statistics")
	}
}

func raiseArtifactReportStatsErr(ctx context.Context, records []state.ArtifactRecord) error {
	params := foghorndb.RaiseArtifactReportStatsParams{
		ArtifactHashes:      make([]string, 0, len(records)),
		StreamInternalNames: make([]string, 0, len(records)),
		AccessCounts:        make([]int64, 0, len(records)),
		LastAccessed:        make([]int64, 0, len(records)),
	}
	for _, a := range records {
		params.ArtifactHashes = append(params.ArtifactHashes, a.ArtifactHash)
		params.StreamInternalNames = append(params.StreamInternalNames, a.StreamName)
		params.AccessCounts = append(params.AccessCounts, a.AccessCount)
		params.LastAccessed = append(params.LastAccessed, a.LastAccessed)
	}
	return foghorndb.New(inventoryDB()).RaiseArtifactReportStats(ctx, params)
}

// applyReportRevisionGuard atomically advances the node's report ordering watermark and reports
// whether the (connectionFence, seq) report is STALE, so a delayed older whole-node report can't
// overwrite newer durable placement. The connection fence is issued monotonically by Foghorn when a
// control connection registers, so a reconnect ranks strictly higher and a delayed report from a
// superseded connection loses. The advance is a single atomic compare-and-set (DO UPDATE only when
// the incoming (fence, seq) beats the stored pair; the unique constraint serializes concurrent
// first inserts, so an absent row can't race). fence==0 or seq==0 is unversioned (internal/
// eviction): it always applies and leaves the watermark untouched.
func applyReportRevisionGuard(ctx context.Context, tx *sql.Tx, nodeID string, connectionFence, seq int64) (stale bool, err error) {
	if connectionFence == 0 || seq == 0 {
		return false, nil
	}
	_, qerr := foghorndb.New(tx).AdvanceNodeArtifactReportWatermark(ctx, foghorndb.AdvanceNodeArtifactReportWatermarkParams{
		NodeID: nodeID, ConnectionFence: connectionFence, Seq: seq,
	})
	if errors.Is(qerr, sql.ErrNoRows) {
		return true, nil // a newer (fence, seq) is already stored — drop this stale report
	}
	if qerr != nil {
		return false, qerr
	}
	return false, nil
}

// applyRefreshRevisionGuard is applyReportRevisionGuard for a presence refresh, which re-asserts the latest written
// snapshot: an equal (connectionFence, seq) applies, only an older pair is stale.
func applyRefreshRevisionGuard(ctx context.Context, tx *sql.Tx, nodeID string, connectionFence, seq int64) (stale bool, err error) {
	if connectionFence == 0 || seq == 0 {
		return false, nil
	}
	_, qerr := foghorndb.New(tx).AdvanceNodeArtifactReportWatermarkForRefresh(ctx, foghorndb.AdvanceNodeArtifactReportWatermarkForRefreshParams{
		NodeID: nodeID, ConnectionFence: connectionFence, Seq: seq,
	})
	if errors.Is(qerr, sql.ErrNoRows) {
		return true, nil
	}
	if qerr != nil {
		return false, qerr
	}
	return false, nil
}

// AllocateNodeControlFence issues a fresh monotonic ownership fence for one node.
// The durable per-node counter matches the comparison domain and survives Redis restarts.
func AllocateNodeControlFence(ctx context.Context, nodeID string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	var fence int64
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var allocateErr error
		fence, allocateErr = foghorndb.New(db).AllocateNodeControlFence(ctx, nodeID)
		return allocateErr
	})
	return fence, err
}

func (r *artifactRepositoryDB) upsertArtifacts(ctx context.Context, nodeID string, artifacts []state.ArtifactRecord) (state.NodeInventoryWrite, error) {
	var result state.NodeInventoryWrite
	err := withInventoryTx(ctx, nodeID, inventoryDB(), func(tx *sql.Tx) error {
		result = state.NodeInventoryWrite{}
		qtx := foghorndb.New(tx)

		var reportFence, reportSeq int64
		if len(artifacts) > 0 {
			reportFence = artifacts[0].ReportConnectionFence
			reportSeq = artifacts[0].ReportSeq
		}
		if stale, gerr := applyReportRevisionGuard(ctx, tx, nodeID, reportFence, reportSeq); gerr != nil {
			return gerr
		} else if stale {
			result.Stale = true
			return errTxRollbackNoop // a newer report already applied; roll back this stale one
		}

		// The poller report is the source of truth for which nodes hold a *materialized*
		// artifact file. Each report that makes a node newly-present (first seen or restored
		// from orphaned) emits a durable GAINED in the same transaction, covering reconnects
		// and sync-complete cache copies. It does NOT observe read-through relay block caches
		// (<asset>.blocks/ directories) — the poller skips directories, so partial edge
		// caches are absent from placement (see docs/architecture/analytics-pipeline.md).
		//
		// All records in one report share the capture time (ArtifactRecord.ReportedAtMs) — that is
		// event time only. The monotonic ordering key for a placement transition is the Postgres
		// per-copy counter assigned when the GAINED/LOST/UPDATED row is
		// emitted, NOT this timestamp.
		var reportedAtMs int64
		if len(artifacts) > 0 {
			reportedAtMs = artifacts[0].ReportedAtMs
		}
		// Copies that already exist unchanged only need their presence refreshed. Every other record is
		// a possible placement transition.
		refreshed, rerr := refreshUnchangedReportedCopies(ctx, qtx, nodeID, reportedAtMs, artifacts)
		if rerr != nil {
			return rerr
		}
		result.Present += len(refreshed)
		changed := make([]state.ArtifactRecord, 0, len(artifacts)-len(refreshed))
		for _, a := range artifacts {
			if refreshed[a.ArtifactHash] {
				continue
			}
			if n := len(changed); n > 0 && changed[n-1].ArtifactHash == a.ArtifactHash {
				changed[n-1] = a // records are sorted by hash; the last file of a hash is the copy
				continue
			}
			changed = append(changed, a)
		}
		present, missing, werr := writeReportedCopies(ctx, tx, nodeID, reportedAtMs, changed)
		if werr != nil {
			return werr
		}
		result.Present += present
		result.Missing = missing

		// A report asserts PRESENCE only: it never negatively diffs a present row that is absent from the
		// report. Absence converges through the routing cordon (ArtifactInventoryReady), fenced takeover on
		// reconnect/disconnect, and the stale sweep below — so a copy the node dropped is orphaned within the
		// stale window rather than immediately.
		//
		return sweepStaleReportedArtifactNodes(ctx, tx, nodeID, reportedAtMs)
	})
	if errors.Is(err, errTxRollbackNoop) {
		return result, nil
	}
	if err != nil {
		return state.NodeInventoryWrite{}, err
	}
	return result, nil
}

// writeReportedCopies makes the records' copies present and emits their transitions, in a fixed number of
// statements: it locks the artifact parents, drops copies a newer node-clock deletion fences, locks and reads the
// prior copies, writes them, and enqueues a GAINED or UPDATED for each one that changed. Locks are taken in
// artifact_hash order. missing lists the records without an artifact row or behind a deletion. Each artifact may
// appear once, and every record carries the report's capture time, reportedAtMs.
func writeReportedCopies(ctx context.Context, tx *sql.Tx, nodeID string, reportedAtMs int64, records []state.ArtifactRecord) (present int, missing []string, err error) {
	if len(records) == 0 {
		return 0, nil, nil
	}
	qtx := foghorndb.New(tx)
	hashes := make([]string, 0, len(records))
	for _, a := range records {
		hashes = append(hashes, a.ArtifactHash)
	}
	parents, err := qtx.LockArtifactPlacementParentsForReport(ctx, hashes)
	if err != nil {
		return 0, nil, err
	}
	tenants := make(map[string]string, len(parents))
	for _, p := range parents {
		tenants[p.ArtifactHash] = p.TenantID
	}
	deleted := make(map[string]bool)
	if reportedAtMs > 0 && len(parents) > 0 {
		fenced, derr := qtx.ListArtifactNodeDeletionsSince(ctx, foghorndb.ListArtifactNodeDeletionsSinceParams{
			NodeID: nodeID, ArtifactHashes: hashes, ReportedAtMs: reportedAtMs,
		})
		if derr != nil {
			return 0, nil, derr
		}
		for _, hash := range fenced {
			deleted[hash] = true
		}
	}

	params := foghorndb.UpsertReportedArtifactNodesParams{NodeID: nodeID, ReportedAtMs: reportedAtMs}
	sizes := make(map[string]int64, len(records))
	for _, a := range records {
		// Inventory can include files whose authoritative artifact row is absent.
		if _, known := tenants[a.ArtifactHash]; !known || deleted[a.ArtifactHash] {
			missing = append(missing, a.ArtifactHash)
			continue
		}
		role := a.Role
		if role == "" {
			role = "cache"
		}
		sizes[a.ArtifactHash] = a.SizeBytes
		params.ArtifactHashes = append(params.ArtifactHashes, a.ArtifactHash)
		params.FilePaths = append(params.FilePaths, a.FilePath)
		params.SizeBytes = append(params.SizeBytes, a.SizeBytes)
		params.Roles = append(params.Roles, role)
		params.Completes = append(params.Completes, a.IsComplete)
		params.AccessCounts = append(params.AccessCounts, a.AccessCount)
		params.LastAccessed = append(params.LastAccessed, a.LastAccessed)
	}
	if len(params.ArtifactHashes) == 0 {
		return 0, missing, nil
	}

	priorRows, err := qtx.LockArtifactNodeStates(ctx, foghorndb.LockArtifactNodeStatesParams{
		NodeID: nodeID, ArtifactHashes: params.ArtifactHashes,
	})
	if err != nil {
		return 0, nil, err
	}
	prior := make(map[string]foghorndb.LockArtifactNodeStatesRow, len(priorRows))
	for _, row := range priorRows {
		prior[row.ArtifactHash] = row
	}
	upserted, err := qtx.UpsertReportedArtifactNodes(ctx, params)
	if err != nil {
		return 0, nil, err
	}
	written := make(map[string]bool, len(upserted))
	changes := make([]nodeCopyChange, 0, len(upserted))
	for _, row := range upserted {
		written[row.ArtifactHash] = true
		before, existed := prior[row.ArtifactHash]
		transition, changed := presentTransition(row.Role, row.IsComplete, !existed, existed, before.IsOrphaned, before.IsComplete, before.Role)
		if !changed {
			continue
		}
		changes = append(changes, nodeCopyChange{
			tenantID: tenants[row.ArtifactHash], hash: row.ArtifactHash, nodeID: nodeID, role: row.Role,
			transition: transition, isComplete: row.IsComplete, sizeBytes: sizes[row.ArtifactHash],
		})
	}
	for _, hash := range params.ArtifactHashes {
		if !written[hash] {
			missing = append(missing, hash)
		}
	}
	if err := enqueueNodeCopies(ctx, tx, changes, reportedAtMs); err != nil {
		return 0, nil, err
	}
	return len(upserted), missing, nil
}

// refreshUnchangedReportedCopies refreshes, in one statement, the reported copies writeReportedCopies would only
// refresh, and returns their artifact hashes.
func refreshUnchangedReportedCopies(ctx context.Context, qtx *foghorndb.Queries, nodeID string, reportedAtMs int64, records []state.ArtifactRecord) (map[string]bool, error) {
	params := foghorndb.RefreshUnchangedReportedArtifactNodesParams{
		ReportedAtMs:   reportedAtMs,
		NodeID:         nodeID,
		ArtifactHashes: make([]string, 0, len(records)),
		FilePaths:      make([]string, 0, len(records)),
		SizeBytes:      make([]int64, 0, len(records)),
		Roles:          make([]string, 0, len(records)),
		Completes:      make([]bool, 0, len(records)),
		AccessCounts:   make([]int64, 0, len(records)),
		LastAccessed:   make([]int64, 0, len(records)),
	}
	for _, a := range records {
		role := a.Role
		if role == "" {
			role = "cache"
		}
		params.ArtifactHashes = append(params.ArtifactHashes, a.ArtifactHash)
		params.FilePaths = append(params.FilePaths, a.FilePath)
		params.SizeBytes = append(params.SizeBytes, a.SizeBytes)
		params.Roles = append(params.Roles, role)
		params.Completes = append(params.Completes, a.IsComplete)
		params.AccessCounts = append(params.AccessCounts, a.AccessCount)
		params.LastAccessed = append(params.LastAccessed, a.LastAccessed)
	}
	hashes, err := qtx.RefreshUnchangedReportedArtifactNodes(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		out[h] = true
	}
	return out, nil
}

// sweepStaleReportedArtifactNodes orphans the node's copies unseen for more than 10 minutes and
// emits a durable LOST for each in tx. Both the full write and the presence refresh run it, so it
// also covers disconnects and any unversioned or eviction path.
func sweepStaleReportedArtifactNodes(ctx context.Context, tx *sql.Tx, nodeID string, reportedAtMs int64) error {
	swept, sweepErr := foghorndb.New(tx).OrphanStaleReportedArtifactNodes(ctx, nodeID)
	if sweepErr != nil {
		return sweepErr
	}
	orphaned := make([]lostRow, 0, len(swept))
	for _, row := range swept {
		orphaned = append(orphaned, lostRow{hash: row.ArtifactHash, role: row.Role})
	}
	return emitLost(ctx, tx, nodeID, orphaned, reportedAtMs)
}

// Invariant: the lifecycle writers below (origin register, cache-fill, orphan, delete) enqueue
// their node-copy transition in the SAME transaction as the artifact_nodes mutation, so state and
// its analytics event commit atomically. DVR segment/progress refreshes and reconciler
// orphan-onboarding are the exception — they emit out-of-band and rely on node-copy reconciliation
// to seed any last_emitted_version=0 row. See docs/architecture/analytics-pipeline.md.

// nodeCopyChange is one placement transition to record. tenantID is the artifact's owning tenant
// (artifact_nodes has none).
type nodeCopyChange struct {
	tenantID, hash, nodeID, role string
	transition                   ipcpb.ArtifactNodeCopyEvent_Transition
	isComplete                   bool
	sizeBytes                    int64
}

// enqueueNodeCopies writes node-copy transitions to the durable outbox within tx, in a fixed number of
// statements. Each takes a fresh monotonic version from its key-scoped counter inside the same transaction (the
// analytics ReplacingMergeTree version), which is also recorded on the row's last_emitted_version (the live
// version on GAINED/UPDATED, 0 on LOST), so reconciliation re-emits only rows the projection is missing. The
// row update is a no-op when the row was already deleted (an explicit-delete LOST). atMs (UnixMilli) is the
// event time; 0 uses emit-time. Each (artifact, node) pair may appear once.
func enqueueNodeCopies(ctx context.Context, tx *sql.Tx, changes []nodeCopyChange, atMs int64) error {
	if len(changes) == 0 {
		return nil
	}
	hashes := make([]string, 0, len(changes))
	nodeIDs := make([]string, 0, len(changes))
	for _, c := range changes {
		if c.tenantID == "" {
			// A live placement mutation MUST commit its node-copy analytics event in the SAME tx (the
			// state-and-capture atomicity invariant). tenant_id is NOT NULL on foghorn.artifacts, so an empty
			// tenant here means the artifact row is missing — we can't attribute the event, so fail the tx
			// rather than silently commit the mutation without it.
			return fmt.Errorf("node-copy emit for artifact %s has no tenant attribution (artifact row missing?) — refusing to commit placement change without its analytics event", c.hash)
		}
		hashes = append(hashes, c.hash)
		nodeIDs = append(nodeIDs, c.nodeID)
	}
	qtx := foghorndb.New(tx)
	allocated, err := qtx.AllocateArtifactNodeCopyVersions(ctx, foghorndb.AllocateArtifactNodeCopyVersionsParams{
		ArtifactHashes: hashes, NodeIds: nodeIDs,
	})
	if err != nil {
		return err
	}
	type copyKey struct{ hash, nodeID string }
	versions := make(map[copyKey]int64, len(allocated))
	for _, row := range allocated {
		versions[copyKey{row.ArtifactHash, row.NodeID}] = row.Version
	}
	if atMs == 0 {
		atMs = time.Now().UnixMilli()
	}
	// last_emitted_version records the version of the last event EMITTED for this row: a
	// present event (GAINED/UPDATED) records the row's live version; a LOST records 0. It
	// proves emission, not that ClickHouse still holds the projection. A raw writer that
	// later restores presence (is_orphaned=false) without emitting leaves it at 0, so both
	// the synchronous RefreshNodeCopy helper and the reconcile backstop re-emit GAINED.
	rowVersions := make([]int64, 0, len(changes))
	events := make([]artifactoutbox.NodeCopyEvent, 0, len(changes))
	for _, c := range changes {
		version, ok := versions[copyKey{c.hash, c.nodeID}]
		if !ok {
			return fmt.Errorf("no node-copy version allocated for artifact %s on node %s", c.hash, c.nodeID)
		}
		rowVersion := version
		if c.transition == ipcpb.ArtifactNodeCopyEvent_LOST {
			rowVersion = 0
		}
		rowVersions = append(rowVersions, rowVersion)
		events = append(events, artifactoutbox.NodeCopyEvent{TenantID: c.tenantID, Data: &ipcpb.ArtifactNodeCopyEvent{
			ArtifactHash: c.hash,
			NodeId:       c.nodeID,
			Role:         c.role,
			Transition:   c.transition,
			IsComplete:   c.isComplete,
			SizeBytes:    c.sizeBytes,
			TimestampMs:  atMs,
			Version:      uint64(version),
		}})
	}
	if err := qtx.SetArtifactNodeLastEmittedVersions(ctx, foghorndb.SetArtifactNodeLastEmittedVersionsParams{
		ArtifactHashes: hashes, NodeIds: nodeIDs, Versions: rowVersions,
	}); err != nil {
		return err
	}
	return artifactoutbox.EnqueueArtifactNodeCopiesTx(ctx, tx, events)
}

// enqueuePlacedNodeCopies is enqueueNodeCopies for changes whose tenants are not known yet. A query error rolls
// the transaction back rather than committing a state change without its telemetry, and so does a missing
// artifact row.
func enqueuePlacedNodeCopies(ctx context.Context, tx *sql.Tx, changes []nodeCopyChange, atMs int64) error {
	if len(changes) == 0 {
		return nil
	}
	hashes := make([]string, 0, len(changes))
	for _, c := range changes {
		hashes = append(hashes, c.hash)
	}
	rows, err := foghorndb.New(tx).ListArtifactPlacementTenants(ctx, hashes)
	if err != nil {
		return err
	}
	tenants := make(map[string]string, len(rows))
	for _, row := range rows {
		tenants[row.ArtifactHash] = row.TenantID
	}
	for i := range changes {
		changes[i].tenantID = tenants[changes[i].hash]
	}
	return enqueueNodeCopies(ctx, tx, changes, atMs)
}

// roleAfterUpsert reflects the origin-wins guard: an existing origin row keeps its
// role; anything else is (or becomes) a cache row.
func roleAfterUpsert(priorRole string, existed bool) string {
	if existed && priorRole == "origin" {
		return "origin"
	}
	return "cache"
}

// emitPresentTx enqueues a node-copy event for a row that is present after an upsert:
// GAINED when it first became present (freshly inserted, or previously orphaned and
// now restored), or UPDATED when an already-present row changed its role or flipped
// incomplete→complete. All inputs are derived atomically after locking the parent
// artifact and then the node row, so even an absent-row insert is serialized and
// concurrent duplicate writes don't double-emit. A pure size change does not emit (size travels in every event's
// absolute state; emitting on size alone would flood on growing DVR copies).
func emitPresentTx(ctx context.Context, tx *sql.Tx, hash, nodeID, role string, isComplete bool, size int64, inserted, priorExisted, priorOrphaned, priorComplete bool, priorRole string, atMs int64) error {
	transition, changed := presentTransition(role, isComplete, inserted, priorExisted, priorOrphaned, priorComplete, priorRole)
	if !changed {
		return nil
	}
	return enqueuePlacedNodeCopies(ctx, tx, []nodeCopyChange{{
		hash: hash, nodeID: nodeID, role: role, transition: transition, isComplete: isComplete, sizeBytes: size,
	}}, atMs)
}

// presentTransition returns the transition a present-making upsert performed, if any.
func presentTransition(role string, isComplete, inserted, priorExisted, priorOrphaned, priorComplete bool, priorRole string) (ipcpb.ArtifactNodeCopyEvent_Transition, bool) {
	becamePresent := inserted || (priorExisted && priorOrphaned)
	presentBefore := priorExisted && !priorOrphaned
	attrChanged := presentBefore && (role != priorRole || (isComplete && !priorComplete))
	switch {
	case becamePresent:
		return ipcpb.ArtifactNodeCopyEvent_GAINED, true
	case attrChanged:
		return ipcpb.ArtifactNodeCopyEvent_UPDATED, true
	default:
		return ipcpb.ArtifactNodeCopyEvent_TRANSITION_UNSPECIFIED, false
	}
}

type lostRow struct {
	hash string
	role string
}

// emitLost enqueues a LOST node-copy event per orphaned/removed row, within tx. atMs
// versions the events in report/signal capture order.
func emitLost(ctx context.Context, tx *sql.Tx, nodeID string, rows []lostRow, atMs int64) error {
	changes := make([]nodeCopyChange, 0, len(rows))
	for _, lr := range rows {
		changes = append(changes, nodeCopyChange{
			hash: lr.hash, nodeID: nodeID, role: lr.role, transition: ipcpb.ArtifactNodeCopyEvent_LOST,
		})
	}
	return enqueuePlacedNodeCopies(ctx, tx, changes, atMs)
}

// GetArtifactSyncInfo retrieves sync tracking info for an artifact
func (r *artifactRepositoryDB) GetArtifactSyncInfo(ctx context.Context, artifactHash string) (*state.ArtifactSyncInfo, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	q := foghorndb.New(db)
	row, err := q.GetArtifactSyncInfo(ctx, artifactHash)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info := state.ArtifactSyncInfo{
		ArtifactHash: row.ArtifactHash, ArtifactType: row.ArtifactType,
		LifecycleStatus: row.Status, SyncStatus: row.SyncStatus,
	}
	if row.S3Url.Valid {
		info.S3URL = row.S3Url.String
	}
	if row.LastSyncAttempt.Valid {
		info.LastSyncAttempt = row.LastSyncAttempt.Time.Unix()
	}
	if row.SyncError.Valid {
		info.SyncError = row.SyncError.String
	}

	rows, err := q.ListArtifactCachedNodes(ctx, artifactHash)
	if err != nil {
		return nil, err
	}
	for _, cached := range rows {
		info.CachedNodes = append(info.CachedNodes, cached.NodeID)
		if cached.CachedAt.Valid && info.CachedAt == 0 {
			info.CachedAt = cached.CachedAt.Time.UnixMilli()
		}
	}

	return &info, nil
}

// SetSyncStatus updates sync status and S3 URL for an artifact
func (r *artifactRepositoryDB) SetSyncStatus(ctx context.Context, artifactHash, status, s3URL string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	// An empty s3URL means "unchanged" (COALESCE keeps the stored value), never "clear" — a sync
	// update must not erase an artifact's durable S3 attribution.
	if status == "synced" {
		return foghorndb.New(db).MarkArtifactSynced(ctx, foghorndb.MarkArtifactSyncedParams{ArtifactHash: artifactHash, S3Url: s3URL})
	}
	return foghorndb.New(db).SetArtifactSyncStatus(ctx, foghorndb.SetArtifactSyncStatusParams{
		ArtifactHash: artifactHash, SyncStatus: status, S3Url: s3URL,
	})
}

// AddCachedNode records that a node has a local copy of an artifact.
// Cache-side write — does NOT downgrade an existing origin row.
func (r *artifactRepositoryDB) AddCachedNode(ctx context.Context, artifactHash, nodeID string) error {
	return r.addCached(ctx, artifactHash, nodeID, "", 0)
}

// AddCachedNodeWithPath records that a node has a local copy of an artifact with path details.
// Cache-side write — does NOT downgrade an existing origin row.
func (r *artifactRepositoryDB) AddCachedNodeWithPath(ctx context.Context, artifactHash, nodeID, filePath string, sizeBytes int64) error {
	return r.addCached(ctx, artifactHash, nodeID, filePath, sizeBytes)
}

// addCached upserts a cache placement and emits GAINED (cache) when the node
// becomes newly present for the artifact and isn't already its origin, bounded to
// genuine transitions (not per-poll churn). Its only production caller is the
// sync-complete path (AddCachedNode). Read-through relay block caches
// (<asset>.blocks/ directories) do not reach this path: the sidecar poller skips
// directories, so partial edge caches are absent from placement telemetry.
func (r *artifactRepositoryDB) addCached(ctx context.Context, artifactHash, nodeID, filePath string, sizeBytes int64) error {
	if db == nil {
		return sql.ErrConnDone
	}

	return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		_, err := AddCachedNodeCopyTx(ctx, tx, artifactHash, nodeID, filePath, sizeBytes, 0)
		return err
	})
}

// AddCachedNodeCopyTx upserts a cache placement and emits GAINED (cache) on a genuine transition,
// inside the caller's transaction. Extracted so the sync-completion path can record the node copy
// atomically with the artifact's terminal transition rather than in a separate connection.
func AddCachedNodeCopyTx(ctx context.Context, tx *sql.Tx, artifactHash, nodeID, filePath string, sizeBytes, nodeClockCompletedAtMs int64) (bool, error) {
	var priorRole string
	var priorOrphaned, priorComplete bool
	existed := true
	// FOR UPDATE serializes concurrent writers on this (artifact, node).
	qtx := foghorndb.New(tx)
	writable, err := lockPlacementWriteAgainstDeletion(ctx, qtx, artifactHash, nodeID, nodeClockCompletedAtMs)
	if err != nil || !writable {
		return writable, err
	}
	prior, priorErr := qtx.LockArtifactNodeState(ctx, foghorndb.LockArtifactNodeStateParams{ArtifactHash: artifactHash, NodeID: nodeID})
	if priorErr != nil {
		if errors.Is(priorErr, sql.ErrNoRows) {
			existed = false
		} else {
			return false, priorErr
		}
	} else {
		priorRole, priorOrphaned, priorComplete = prior.Role, prior.IsOrphaned.Bool, prior.IsComplete
	}
	upserted, uerr := qtx.UpsertCachedArtifactNode(ctx, foghorndb.UpsertCachedArtifactNodeParams{
		ArtifactHash: artifactHash, NodeID: nodeID, FilePath: filePath, SizeBytes: sizeBytes,
		ReportedAtMs: nodeClockCompletedAtMs,
	})
	if uerr != nil {
		return false, uerr
	}
	// Emit the persisted row size, not the caller's argument: AddCachedNode passes 0,
	// but the row (via COALESCE in the upsert) keeps the real size from a prior write —
	// so the transition doesn't erase a known size to NULL.
	emitSize := sizeBytes
	if upserted.Valid {
		emitSize = upserted.Int64
	}
	// AddCachedNode fires after a successful sync, so the cache copy is complete. This
	// emits even when the row already existed present-but-incomplete (a poller row a
	// sync just completed), because emitPresentTx also fires on incomplete→complete.
	if err := emitPresentTx(ctx, tx, artifactHash, nodeID, roleAfterUpsert(priorRole, existed),
		true, emitSize, !existed, existed, priorOrphaned, priorComplete, priorRole, nodeClockCompletedAtMs); err != nil {
		return false, err
	}
	return true, nil
}

// lockPlacementWriteAgainstDeletion establishes the shared lock order for
// node-copy writers and rejects a node-clock observation superseded by a point
// deletion. Zero is the rolling-upgrade compatibility value and remains
// permissive because it cannot be compared to a deletion timestamp.
func lockPlacementWriteAgainstDeletion(ctx context.Context, qtx *foghorndb.Queries, artifactHash, nodeID string, nodeClockObservedAtMs int64) (bool, error) {
	if _, err := qtx.LockArtifactPlacementParent(ctx, artifactHash); err != nil {
		return false, err
	}
	return placementPermittedByDeletionWatermark(ctx, qtx, artifactHash, nodeID, nodeClockObservedAtMs)
}

func placementPermittedByDeletionWatermark(ctx context.Context, qtx *foghorndb.Queries, artifactHash, nodeID string, nodeClockObservedAtMs int64) (bool, error) {
	deletionWatermark, err := qtx.GetArtifactNodeDeletionWatermark(ctx, foghorndb.GetArtifactNodeDeletionWatermarkParams{
		ArtifactHash: artifactHash,
		NodeID:       nodeID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return nodeClockObservedAtMs <= 0 || deletionWatermark < nodeClockObservedAtMs, nil
}

// RegisterDVRRecordingOrigin registers the DVR recording node as origin (with base_url)
// through the transactional transition path, so a cache→origin promotion emits UPDATED
// instead of being missed by presence-only refresh. It mirrors RegisterOriginArtifact
// but keeps the parent DVR incomplete.
func (r *artifactRepositoryDB) RegisterDVRRecordingOrigin(ctx context.Context, artifactHash, nodeID, baseURL string) error {
	if db == nil {
		return sql.ErrConnDone
	}

	return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		qtx := foghorndb.New(tx)

		var priorRole string
		var priorComplete, priorOrphaned bool
		priorExisted := true
		if _, lockErr := qtx.LockArtifactPlacementParent(ctx, artifactHash); lockErr != nil {
			return lockErr
		}
		prior, priorErr := qtx.LockDVRRecordingOrigin(ctx, foghorndb.LockDVRRecordingOriginParams{ArtifactHash: artifactHash, NodeID: nodeID})
		if priorErr != nil {
			if errors.Is(priorErr, sql.ErrNoRows) {
				priorExisted = false
			} else {
				return priorErr
			}
		} else {
			priorRole, priorComplete, priorOrphaned = prior.Role, prior.IsComplete, prior.IsOrphaned.Bool
		}
		upserted, uerr := qtx.UpsertDVRRecordingOrigin(ctx, foghorndb.UpsertDVRRecordingOriginParams{
			ArtifactHash: artifactHash, NodeID: nodeID, BaseUrl: baseURL,
		})
		if uerr != nil {
			return uerr
		}
		return emitPresentTx(ctx, tx, artifactHash, nodeID, "origin", upserted, 0,
			!priorExisted, priorExisted, priorOrphaned, priorComplete, priorRole, 0)
	})
}

// RegisterOriginArtifact marks a node as the origin — the producer that finalized
// the file locally and can serve it as a full-file peer-relay source while that
// local copy survives. It is NOT the durable copy (that lives in object storage);
// the origin's local file is transient and orphaned by the same cleanup as a cache.
// Called from finalizers that wrote the file to disk: clip create, processing
// finalize, and DVR chapter finalize (each with its own VOD artifact hash).
// complete=true flips is_complete authoritative; pass complete=false at recording
// start to register the row before finalization.
//
// Idempotent for the same writer. Origin upserts always set role to
// 'origin'; once set, only another origin write can flip is_complete
// (cache writes via AddCachedNode* preserve the existing
// role/is_complete via their own guards).
// RegisterOriginArtifactTx performs the origin upsert + node-copy transition emission on the
// CALLER's transaction, so a caller (e.g. processing completion) can make origin placement part
// of one atomic terminal transition. RegisterOriginArtifact wraps this in its own tx.
func RegisterOriginArtifactTx(ctx context.Context, tx *sql.Tx, artifactHash, nodeID, filePath string, sizeBytes int64, complete bool) error {
	qtx := foghorndb.New(tx)
	// FOR UPDATE-locked prior read drives atomic transition detection. priorRole lets
	// emitPresentTx emit UPDATED when a present cache copy is promoted to origin.
	var priorRole string
	var priorComplete, priorOrphaned bool
	priorExisted := true
	if _, lockErr := qtx.LockArtifactPlacementParent(ctx, artifactHash); lockErr != nil {
		return lockErr
	}
	prior, priorErr := qtx.LockDVRRecordingOrigin(ctx, foghorndb.LockDVRRecordingOriginParams{ArtifactHash: artifactHash, NodeID: nodeID})
	if priorErr != nil {
		if errors.Is(priorErr, sql.ErrNoRows) {
			priorExisted = false
		} else {
			return priorErr
		}
	} else {
		priorRole, priorComplete, priorOrphaned = prior.Role, prior.IsComplete, prior.IsOrphaned.Bool
	}
	upserted, uerr := qtx.UpsertOriginArtifactNode(ctx, foghorndb.UpsertOriginArtifactNodeParams{
		ArtifactHash: artifactHash, NodeID: nodeID, FilePath: filePath, SizeBytes: sizeBytes, IsComplete: complete,
	})
	if uerr != nil {
		return uerr
	}
	// GAINED when the origin copy first becomes present; UPDATED when an already-present
	// copy is promoted to origin or flips incomplete→complete.
	return emitPresentTx(ctx, tx, artifactHash, nodeID, "origin", upserted, sizeBytes,
		!priorExisted, priorExisted, priorOrphaned, priorComplete, priorRole, 0)
}

func (r *artifactRepositoryDB) RegisterOriginArtifact(ctx context.Context, artifactHash, nodeID, filePath string, sizeBytes int64, complete bool) error {
	if db == nil {
		return sql.ErrConnDone
	}

	return database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		return RegisterOriginArtifactTx(ctx, tx, artifactHash, nodeID, filePath, sizeBytes, complete)
	})
}

// ListOriginNodes returns node IDs that hold the canonical full file
// for an artifact and have is_complete=true AND are not orphaned.
// Empty result means no peer-relay fallback source is available.
func (r *artifactRepositoryDB) ListOriginNodes(ctx context.Context, artifactHash string) ([]string, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	return foghorndb.New(db).ListOriginNodes(ctx, artifactHash)
}

// GetCachedAt retrieves the cached_at timestamp for calculating warm duration
func (r *artifactRepositoryDB) GetCachedAt(ctx context.Context, artifactHash string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	cachedAt, err := foghorndb.New(db).GetArtifactCachedAt(ctx, artifactHash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return cachedAt.UnixMilli(), nil
}

// IsSynced returns true if the artifact is synced to S3
func (r *artifactRepositoryDB) IsSynced(ctx context.Context, artifactHash string) (bool, error) {
	if db == nil {
		return false, sql.ErrConnDone
	}
	return foghorndb.New(db).IsArtifactSynced(ctx, artifactHash)
}

// ListAllNodeArtifacts returns all non-orphaned artifacts grouped by node ID (for rehydration)
func (r *artifactRepositoryDB) ListAllNodeArtifacts(ctx context.Context) (map[string][]state.ArtifactRecord, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}

	rows, err := foghorndb.New(db).ListAllNodeArtifacts(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]state.ArtifactRecord)
	for _, row := range rows {
		result[row.NodeID] = append(result[row.NodeID], state.ArtifactRecord{
			ArtifactHash: row.ArtifactHash, ArtifactType: row.ArtifactType, StreamName: row.StreamInternalName,
			FilePath: row.FilePath, SizeBytes: row.SizeBytes, CreatedAt: row.CreatedAt,
			AccessCount: row.AccessCount, LastAccessed: row.LastAccessed,
		})
	}
	return result, nil
}

// ReconcileNodeCopies emits GAINED for present local copies that have never been emitted
// (last_emitted_version = 0) — i.e. rows created by non-emitting writers (DVR-start / reconciler /
// segment inserts, which leave last_emitted_version at its default 0). The rows are announced
// under `FOR UPDATE`, so they cannot race a concurrent LOST: the LOST either commits first
// (row is then orphaned/gone and skipped) or waits and then supersedes this GAINED with a
// higher version. Once emitted a row's last_emitted_version is > 0 and it is never re-emitted,
// so this never mints fake transition history for stable rows. Safe to run on every replica
// (the row locks and the version guard make it idempotent) and on a timer (a partial index
// holds only the un-emitted rows). Returns the count emitted.
func (r *artifactRepositoryDB) ReconcileNodeCopies(ctx context.Context) (int, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}

	// (1) Durable disconnect-loss backstop: orphan + LOST for present rows unseen well
	// past the per-node poll sweep. A gone node never reports again, so if its one-shot
	// disconnect-orphan failed nothing else would ever emit its LOST; this heals that.
	emitted, err := r.sweepStalePresent(ctx)
	if err != nil {
		return emitted, err
	}

	// (2) Seed never-emitted present copies (last_emitted_version = 0): copies created by
	// non-emitting writers (DVR-start / reconciler / segment inserts). Each transaction locks
	// up to reconcileSeedBatch of them in one statement and announces them with the set-based
	// node-copy statements, so its round trips do not grow with the batch. A pass stops after
	// reconcileSeedPassMax copies or a short batch; the next pass picks up the remainder.
	for seeded := 0; seeded < reconcileSeedPassMax; {
		n, serr := r.seedUnemittedNodeCopies(ctx)
		emitted += n
		seeded += n
		if serr != nil {
			return emitted, serr
		}
		if n < reconcileSeedBatch {
			break
		}
	}
	return emitted, nil
}

// reconcileSeedBatch is how many copies one reconcile transaction locks and announces,
// reconcileSeedPassMax bounds the copies one pass announces, and reconcileSeedTimeout one batch.
const (
	reconcileSeedBatch   = 200
	reconcileSeedPassMax = 1000
	reconcileSeedTimeout = 30 * time.Second
)

// seedUnemittedNodeCopies announces one batch of present copies no event has announced yet. The rows are locked
// with SKIP LOCKED, so replicas running the same pass split the backlog instead of waiting for each other, and a
// row that a concurrent LOST orphaned or deleted is no longer selected.
func (r *artifactRepositoryDB) seedUnemittedNodeCopies(ctx context.Context) (int, error) {
	batchCtx, cancel := context.WithTimeout(ctx, reconcileSeedTimeout)
	defer cancel()
	var seeded int
	err := database.WithRetryablePostgresTx(batchCtx, backgroundDB(), nil, func(tx *sql.Tx) error {
		seeded = 0
		rows, err := foghorndb.New(tx).LockUnemittedArtifactNodes(batchCtx, reconcileSeedBatch)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return errTxRollbackNoop
		}
		changes := make([]nodeCopyChange, 0, len(rows))
		for _, row := range rows {
			role := row.Role
			if role == "" {
				role = "cache"
			}
			changes = append(changes, nodeCopyChange{
				tenantID: row.TenantID, hash: row.ArtifactHash, nodeID: row.NodeID, role: role,
				transition: ipcpb.ArtifactNodeCopyEvent_GAINED, isComplete: row.IsComplete, sizeBytes: row.SizeBytes,
			})
		}
		// enqueueNodeCopies mints a fresh version per copy and records it on the row, so later passes skip it and
		// any later LOST supersedes it.
		if err := enqueueNodeCopies(batchCtx, tx, changes, 0); err != nil {
			return err
		}
		seeded = len(changes)
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return seeded, nil
}

// sweepStalePresent orphans present rows whose last_seen_at is well past the 10-minute
// per-node poll sweep and emits LOST for each, bounded per pass. LOST always supersedes
// (fresh monotonic version), so a node that legitimately returns is re-GAINED with an
// even newer version — no lost update.
func (r *artifactRepositoryDB) sweepStalePresent(ctx context.Context) (int, error) {
	var orphanedCount int
	err := database.WithRetryablePostgresTx(ctx, backgroundDB(), nil, func(tx *sql.Tx) error {
		orphanedCount = 0
		qtx := foghorndb.New(tx)

		// FOR UPDATE SKIP LOCKED locks each candidate so two replicas can't both orphan it;
		// the final UPDATE re-checks is_orphaned + last_seen_at so a heartbeat landing between
		// selection and update (refreshing last_seen_at, or a concurrent restore) is not
		// clobbered — that row simply isn't updated and emits no LOST.
		rows, err := qtx.OrphanGloballyStaleArtifactNodes(ctx)
		if err != nil {
			return err
		}
		changes := make([]nodeCopyChange, 0, len(rows))
		for _, row := range rows {
			changes = append(changes, nodeCopyChange{
				hash: row.ArtifactHash, nodeID: row.NodeID, role: row.Role, transition: ipcpb.ArtifactNodeCopyEvent_LOST,
			})
		}
		if eerr := enqueuePlacedNodeCopies(ctx, tx, changes, 0); eerr != nil {
			return eerr
		}
		orphanedCount = len(changes)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return orphanedCount, nil
}

// RefreshNodeCopy synchronously re-emits GAINED for one present copy whose analytics
// projection is absent (last_emitted_version=0). Writers that restore/create presence
// outside the emitting paths call it so the transition lands immediately; it is the
// same locked, idempotent operation reconciliation runs, so a no-op when the copy is
// already present or gone.
func (r *artifactRepositoryDB) RefreshNodeCopy(ctx context.Context, artifactHash, nodeID string) error {
	if db == nil {
		return sql.ErrConnDone
	}
	_, err := r.reconcileOne(ctx, db, artifactHash, nodeID)
	return err
}

// reconcileOne emits GAINED for one still-present, still-unemitted copy under FOR UPDATE
// SKIP LOCKED (so a concurrent replica's lock doesn't block or double-emit). Returns
// whether it actually emitted (false when the row raced away or was already emitted).
// conn is the caller's pool: the periodic reconcile runs on the background pool.
func (r *artifactRepositoryDB) reconcileOne(ctx context.Context, conn *sql.DB, artifactHash, nodeID string) (bool, error) {
	var emitted bool
	err := database.WithRetryablePostgresTx(ctx, conn, nil, func(tx *sql.Tx) error {
		emitted = false
		row, err := foghorndb.New(tx).LockUnemittedArtifactNode(ctx, foghorndb.LockUnemittedArtifactNodeParams{
			ArtifactHash: artifactHash, NodeID: nodeID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errTxRollbackNoop // orphaned/deleted/gone, or locked by another replica
		}
		if err != nil {
			return err
		}
		if row.LastEmittedVersion != 0 {
			return errTxRollbackNoop // already emitted by a concurrent path
		}
		role := row.Role
		if role == "" {
			role = "cache"
		}
		// enqueueNodeCopies mints a fresh version and records it on the row, so subsequent
		// reconciles skip it and any later LOST supersedes it.
		if err := enqueueNodeCopies(ctx, tx, []nodeCopyChange{{
			tenantID: row.TenantID, hash: artifactHash, nodeID: nodeID, role: role,
			transition: ipcpb.ArtifactNodeCopyEvent_GAINED, isComplete: row.IsComplete, sizeBytes: row.SizeBytes,
		}}, 0); err != nil {
			return err
		}
		emitted = true
		return nil
	})
	if errors.Is(err, errTxRollbackNoop) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return emitted, nil
}

// DeleteNodeArtifact removes one node's local-copy row (explicit deletion/eviction)
// and emits a LOST placement in the same transaction, so the analytics projection
// doesn't keep the node present=true after the copy is gone. The timestamp is the
// node clock from the deletion signal and fences older placement observations.
func (r *artifactRepositoryDB) DeleteNodeArtifact(ctx context.Context, artifactHash, nodeID string, nodeClockDeletedAtMs int64) (state.NodeArtifactDeletionOutcome, error) {
	if db == nil {
		return "", sql.ErrConnDone
	}

	var outcome state.NodeArtifactDeletionOutcome
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		var txErr error
		outcome, txErr = DeleteNodeArtifactTx(ctx, tx, artifactHash, nodeID, nodeClockDeletedAtMs)
		return txErr
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// DeleteNodeArtifactTx orphans one (artifact, node) copy and emits LOST when it was present, inside
// the caller's transaction — so a completion handler can drop a failed node's copy atomically with
// the artifact's status transition (e.g. local_missing recovery).
func DeleteNodeArtifactTx(ctx context.Context, tx *sql.Tx, artifactHash, nodeID string, nodeClockDeletedAtMs int64) (state.NodeArtifactDeletionOutcome, error) {
	qtx := foghorndb.New(tx)
	if _, err := qtx.LockArtifactPlacementParent(ctx, artifactHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state.NodeArtifactDeletionParentMissing, nil
		}
		return "", err
	}
	role, err := qtx.DeleteArtifactNodeIfNotNewer(ctx, foghorndb.DeleteArtifactNodeIfNotNewerParams{
		ArtifactHash: artifactHash,
		NodeID:       nodeID,
		DeletedAtMs:  nodeClockDeletedAtMs,
	})
	if errors.Is(err, sql.ErrNoRows) {
		_, placementErr := qtx.LockArtifactNodeState(ctx, foghorndb.LockArtifactNodeStateParams{
			ArtifactHash: artifactHash,
			NodeID:       nodeID,
		})
		if placementErr == nil {
			return state.NodeArtifactDeletionFenced, nil
		}
		if errors.Is(placementErr, sql.ErrNoRows) {
			return state.NodeArtifactDeletionAbsent, nil
		}
		return "", placementErr
	}
	if err != nil {
		return "", err
	}
	if err := emitLost(ctx, tx, nodeID, []lostRow{{hash: artifactHash, role: role}}, nodeClockDeletedAtMs); err != nil {
		return "", err
	}
	return state.NodeArtifactDeletionApplied, nil
}

func (r *artifactRepositoryDB) MarkNodeArtifactsOrphaned(ctx context.Context, nodeID string, reportedAtMs int64, reportFence, reportSeq int64) error {
	if db == nil {
		return sql.ErrConnDone
	}

	err := database.WithRetryablePostgresTx(ctx, backgroundDB(), nil, func(tx *sql.Tx) error {
		// Reject a stale empty report: without this, a delayed older "node holds nothing" report could
		// orphan copies a newer report already restored (the described corruption).
		if stale, gerr := applyReportRevisionGuard(ctx, tx, nodeID, reportFence, reportSeq); gerr != nil {
			return gerr
		} else if stale {
			return errTxRollbackNoop
		}

		// Orphan every present copy on the node except an incomplete origin row (an active DVR still being
		// written). Runs only on the eviction/disconnect path; reports never drive a negative diff here.
		rows, err := foghorndb.New(tx).OrphanNodeArtifacts(ctx, nodeID)
		if err != nil {
			return err
		}
		orphaned := make([]lostRow, 0, len(rows))
		for _, row := range rows {
			orphaned = append(orphaned, lostRow{hash: row.ArtifactHash, role: row.Role})
		}
		return emitLost(ctx, tx, nodeID, orphaned, reportedAtMs)
	})
	if errors.Is(err, errTxRollbackNoop) {
		return nil
	}
	return err
}

func (r *artifactRepositoryDB) NeedsVODDtshSync(ctx context.Context, artifactHash string) bool {
	if db == nil {
		return false
	}
	needsSync, err := foghorndb.New(backgroundDB()).VODNeedsDtshSync(ctx, artifactHash)
	if err != nil {
		return false
	}
	return needsSync
}
