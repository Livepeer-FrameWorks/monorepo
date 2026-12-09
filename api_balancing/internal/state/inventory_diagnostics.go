package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// NodeInventoryDiagnosis is what one replica knows about the durable inventory of a node whose reports it
// writes.
type NodeInventoryDiagnosis struct {
	NodeID string `json:"node_id"`
	// PresenceRefreshedAt is when this replica last made the node's copies present, by a full write, a refresh
	// or a warm-up; zero when it has not yet.
	PresenceRefreshedAt time.Time `json:"presence_refreshed_at"`
	LastWriteAt         time.Time `json:"last_write_at"`
	LastWriteKind       string    `json:"last_write_kind"`
	LastWriteResult     string    `json:"last_write_result"`
	LastWriteError      string    `json:"last_write_error,omitempty"`
	// Failures counts failed writes, refreshes and warm-ups by inventoryFailureKind.
	Failures map[string]int64 `json:"failures,omitempty"`
	// CommitRestartReplays counts writes replayed after YugabyteDB refused their COMMIT for a restart.
	CommitRestartReplays int64 `json:"commit_restart_replays"`
	// CopiesHeld counts the copies of the node's last written snapshot that the database placed.
	CopiesHeld int `json:"copies_held"`
}

// DatabasePoolStats is database/sql's view of one connection pool of a replica.
type DatabasePoolStats struct {
	Name              string `json:"name"`
	MaxOpen           int    `json:"max_open"`
	Open              int    `json:"open"`
	InUse             int    `json:"in_use"`
	Idle              int    `json:"idle"`
	WaitCount         int64  `json:"wait_count"`
	WaitDurationMs    int64  `json:"wait_duration_ms"`
	MaxIdleClosed     int64  `json:"max_idle_closed"`
	MaxIdleTimeClosed int64  `json:"max_idle_time_closed"`
	MaxLifetimeClosed int64  `json:"max_lifetime_closed"`
}

// ReplicaInventoryDiagnosis is one replica's report: its database pools, the nodes whose inventory it writes, and
// the HA relay address its peers use to read its other in-memory diagnostics.
type ReplicaInventoryDiagnosis struct {
	ReplicaID  string                   `json:"replica_id"`
	ObservedAt time.Time                `json:"observed_at"`
	RelayAddr  string                   `json:"relay_addr,omitempty"`
	Pools      []DatabasePoolStats      `json:"pools"`
	Nodes      []NodeInventoryDiagnosis `json:"nodes"`
}

type nodeInventoryDiag struct {
	lastWriteAt     time.Time
	lastWriteKind   string
	lastWriteResult string
	lastWriteError  string
	failures        map[string]int64
	replays         int64
}

// inventoryFailureKind classifies a failed inventory database call.
func inventoryFailureKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	code := database.SQLState(err)
	switch {
	case code == "XX000" && strings.Contains(strings.ToLower(err.Error()), "commit of transaction that requires restart"):
		return "commit_restart"
	case code == "40001":
		return "serialization"
	case code == "40P01":
		return "deadlock"
	case strings.HasPrefix(code, "08"):
		return "connection"
	}
	return "other"
}

// recordOutcome stores the outcome of a write, refresh or warm-up that started at generation gen of the node.
func (w *inventoryWriter) recordOutcome(nodeID string, gen uint64, kind, result string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.gen[nodeID] != gen {
		return
	}
	d := w.diag[nodeID]
	if d == nil {
		d = &nodeInventoryDiag{}
		w.diag[nodeID] = d
	}
	d.lastWriteAt, d.lastWriteKind, d.lastWriteResult, d.lastWriteError = w.now(), kind, result, ""
	if err != nil {
		d.lastWriteError = err.Error()
		if d.failures == nil {
			d.failures = make(map[string]int64)
		}
		d.failures[inventoryFailureKind(err)]++
	}
}

// noteCommitReplay counts one replay of a node's inventory write after a refused COMMIT.
func (w *inventoryWriter) noteCommitReplay(nodeID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.diag[nodeID]
	if d == nil {
		d = &nodeInventoryDiag{}
		w.diag[nodeID] = d
	}
	d.replays++
}

// diagnostics reports every node this writer holds a memo, a warm-up or an outcome for, sorted by node.
func (w *inventoryWriter) diagnostics() []NodeInventoryDiagnosis {
	w.mu.Lock()
	defer w.mu.Unlock()
	byNode := make(map[string]*NodeInventoryDiagnosis)
	get := func(nodeID string) *NodeInventoryDiagnosis {
		if d := byNode[nodeID]; d != nil {
			return d
		}
		d := &NodeInventoryDiagnosis{NodeID: nodeID}
		byNode[nodeID] = d
		return d
	}
	for nodeID, m := range w.memo {
		d := get(nodeID)
		d.PresenceRefreshedAt = m.lastSeen
		for hash := range m.prints {
			if !m.missing[hash] {
				d.CopiesHeld++
			}
		}
	}
	for nodeID, wm := range w.warm {
		if d := get(nodeID); d.PresenceRefreshedAt.IsZero() {
			d.PresenceRefreshedAt = wm.lastSeen
		}
	}
	for nodeID, src := range w.diag {
		d := get(nodeID)
		d.LastWriteAt, d.LastWriteKind, d.LastWriteResult, d.LastWriteError = src.lastWriteAt, src.lastWriteKind, src.lastWriteResult, src.lastWriteError
		d.CommitRestartReplays = src.replays
		if len(src.failures) > 0 {
			d.Failures = make(map[string]int64, len(src.failures))
			for k, v := range src.failures {
				d.Failures[k] = v
			}
		}
	}
	out := make([]NodeInventoryDiagnosis, 0, len(byNode))
	for _, d := range byNode {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out
}

// InventoryDiagnostics reports the durable inventory state of every node whose reports this replica writes.
func (sm *StreamStateManager) InventoryDiagnostics() []NodeInventoryDiagnosis {
	if sm == nil || sm.inventoryWriter == nil {
		return nil
	}
	return sm.inventoryWriter.diagnostics()
}

// NoteInventoryCommitReplay counts one replay of the node's inventory write after YugabyteDB refused its COMMIT.
func (sm *StreamStateManager) NoteInventoryCommitReplay(nodeID string) {
	if sm == nil || sm.inventoryWriter == nil || nodeID == "" {
		return
	}
	sm.inventoryWriter.noteCommitReplay(nodeID)
}

// inventoryDiagnosticsRetention is how long a replica's published report stays in Redis without being replaced
// before the next publisher removes it.
const inventoryDiagnosticsRetention = 10 * time.Minute

func (r *RedisStateStore) keyInventoryDiagnostics() string {
	return fmt.Sprintf("{%s}:inventory_diagnostics", r.clusterID)
}

// PutInventoryDiagnostics publishes this replica's report and removes reports of replicas that stopped
// publishing more than inventoryDiagnosticsRetention ago.
func (r *RedisStateStore) PutInventoryDiagnostics(ctx context.Context, report ReplicaInventoryDiagnosis) error {
	payload, err := json.Marshal(report)
	if err != nil {
		return err
	}
	key := r.keyInventoryDiagnostics()
	if setErr := r.client.HSet(ctx, key, report.ReplicaID, payload).Err(); setErr != nil {
		return setErr
	}
	reports, err := r.ListInventoryDiagnostics(ctx)
	if err != nil {
		return err
	}
	for _, other := range reports {
		if report.ObservedAt.Sub(other.ObservedAt) > inventoryDiagnosticsRetention {
			if delErr := r.client.HDel(ctx, key, other.ReplicaID).Err(); delErr != nil {
				return delErr
			}
		}
	}
	return nil
}

// ListInventoryDiagnostics reads every replica's last published report, sorted by replica.
func (r *RedisStateStore) ListInventoryDiagnostics(ctx context.Context) ([]ReplicaInventoryDiagnosis, error) {
	raw, err := r.client.HGetAll(ctx, r.keyInventoryDiagnostics()).Result()
	if err != nil {
		return nil, err
	}
	out := make([]ReplicaInventoryDiagnosis, 0, len(raw))
	for replicaID, payload := range raw {
		var report ReplicaInventoryDiagnosis
		if err := json.Unmarshal([]byte(payload), &report); err != nil {
			report = ReplicaInventoryDiagnosis{ReplicaID: replicaID}
		}
		report.ReplicaID = replicaID
		out = append(out, report)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ReplicaID < out[j].ReplicaID })
	return out, nil
}

// InventoryDiagnosticsPublishInterval is how often a replica publishes its inventory report.
const InventoryDiagnosticsPublishInterval = 15 * time.Second

// RunInventoryDiagnosticsPublisher publishes this replica's inventory report every
// InventoryDiagnosticsPublishInterval until ctx ends, so any replica can answer for its peers. relayAddr is read
// on every publish, as the HA relay starts after the publisher.
func RunInventoryDiagnosticsPublisher(ctx context.Context, store *RedisStateStore, replicaID string, relayAddr func() string, pools func() []DatabasePoolStats, log logging.Logger) {
	ticker := time.NewTicker(InventoryDiagnosticsPublishInterval)
	defer ticker.Stop()
	for {
		report := ReplicaInventoryDiagnosis{ReplicaID: replicaID, ObservedAt: time.Now().UTC(), Nodes: DefaultManager().InventoryDiagnostics()}
		if relayAddr != nil {
			report.RelayAddr = relayAddr()
		}
		if pools != nil {
			report.Pools = pools()
		}
		putCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := store.PutInventoryDiagnostics(putCtx, report); err != nil && log != nil && ctx.Err() == nil {
			log.WithError(err).Warn("Failed to publish inventory diagnostics")
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
