package triggers

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// observationRefused reports whether a node's observation of a tenant's
// stream must not reach stream state or analytics: its cluster may not serve
// the tenant and it holds no session admitted for the stream. An entitlement
// that cannot be read does not refuse, so an outage never blanks the state of
// running media.
func (p *Processor) observationRefused(ctx context.Context, trigger *ipcpb.MistTrigger, sessionCluster, tenantID, streamName string) bool {
	return tenantID != "" &&
		errors.Is(attributeNodeReport(p, ctx, trigger, sessionCluster, tenantID, streamName, reportServe, ""), errReportRefused)
}

const (
	// A node lists all its streams every few seconds, so a decision is held.
	// A refusal is held briefly: a new grant or publisher makes the stream
	// observable with the next report.
	snapshotAllowedTTL = 30 * time.Second
	snapshotRefusedTTL = 5 * time.Second
	// maxSnapshotDecisions bounds decisions held for stream names nodes chose.
	maxSnapshotDecisions = 65536
	// A snapshot is applied within these budgets. Streams this cell already
	// knows are decided first and separately, so names listed only to burn the
	// budget cannot make a live stream's owner go unchecked.
	snapshotKnownBudget   = 2 * time.Second
	snapshotUnknownBudget = 2 * time.Second
)

type snapshotDecision struct {
	refused bool
	until   time.Time
}

type snapshotDecisions struct {
	mu      sync.Mutex
	entries map[string]snapshotDecision
}

func (d *snapshotDecisions) load(key string) (refused, held bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[key]
	return entry.refused, ok && time.Now().Before(entry.until)
}

// last returns the most recent verdict for key, including one that is due for
// a new check.
func (d *snapshotDecisions) last(key string) (refused, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[key]
	return entry.refused, ok
}

func (d *snapshotDecisions) store(key string, refused bool) {
	ttl := snapshotAllowedTTL
	if refused {
		ttl = snapshotRefusedTTL
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.entries == nil {
		d.entries = make(map[string]snapshotDecision)
	}
	if len(d.entries) >= maxSnapshotDecisions {
		for k, entry := range d.entries {
			if !now.Before(entry.until) {
				delete(d.entries, k)
			}
		}
		if len(d.entries) >= maxSnapshotDecisions {
			clear(d.entries)
		}
	}
	d.entries[key] = snapshotDecision{refused: refused, until: now.Add(ttl)}
}

// refusedSnapshotStreams returns the streams of a node snapshot whose owner
// the node may not report on. The rest of the snapshot applies.
func (p *Processor) refusedSnapshotStreams(trigger *ipcpb.MistTrigger, streams map[string]*ipcpb.StreamData) map[string]bool {
	refused := make(map[string]bool)
	sessionCluster := trigger.GetClusterId()
	decide := func(ctx context.Context, name, tenantID string) {
		if tenantID == "" || ctx.Err() != nil {
			return
		}
		verdict := p.observationRefused(ctx, trigger, sessionCluster, tenantID, name)
		if ctx.Err() != nil {
			return
		}
		p.snapshotDecisions.store("stream\x1f"+trigger.GetNodeId()+"\x1f"+name, verdict)
		if verdict {
			refused[name] = true
		}
	}

	var unknown []string
	knownCtx, cancelKnown := context.WithTimeout(context.Background(), snapshotKnownBudget)
	defer cancelKnown()
	for name := range streams {
		if held, ok := p.snapshotDecisions.load("stream\x1f" + trigger.GetNodeId() + "\x1f" + name); ok {
			if held {
				refused[name] = true
			}
			continue
		}
		if registry := control.StreamRegistryInstance; registry != nil {
			if entry, ok := registry.CachedSourceByInternalName(mist.ExtractInternalName(name)); ok && entry.TenantID != "" {
				decide(knownCtx, name, entry.TenantID)
				continue
			}
		}
		unknown = append(unknown, name)
	}
	sort.Strings(unknown)
	unknownCtx, cancelUnknown := context.WithTimeout(context.Background(), snapshotUnknownBudget)
	defer cancelUnknown()
	for _, name := range unknown {
		if unknownCtx.Err() != nil {
			break
		}
		info, err := p.applyStreamContextWithContextError(unknownCtx, nil, name)
		if info.TenantID == "" {
			// Nobody's stream as far as this cell can tell; asking again for
			// every report would send its name to the control plane each time.
			if err == nil || errors.Is(err, errStreamIdentifierNotFound) {
				p.snapshotDecisions.store("stream\x1f"+trigger.GetNodeId()+"\x1f"+name, false)
			}
			continue
		}
		decide(unknownCtx, name, info.TenantID)
	}
	return refused
}

// inventoryOwnerBatch bounds the artifacts whose owners one statement reads.
const inventoryOwnerBatch = 2000

// admissibleInventory returns the reported artifacts that may join the node's
// inventory. A node of a cluster that may not serve an artifact's tenant
// cannot add it: viewers would be sent to the node and the tenant charged for
// its bytes. A copy already recorded on the node stays, so it can still be
// deleted after its cluster loses access. An artifact this cell has no row for
// stays too; it is checked again wherever its owner is resolved.
func (p *Processor) admissibleInventory(trigger *ipcpb.MistTrigger, artifacts []*ipcpb.StoredArtifact) []*ipcpb.StoredArtifact {
	nodeID := trigger.GetNodeId()
	cluster := strings.TrimSpace(p.resolveNodeClusterID(nodeID))
	if cluster == "" {
		cluster = strings.TrimSpace(trigger.GetClusterId())
	}
	db := control.GetDB()
	if len(artifacts) == 0 || cluster == "" || db == nil || control.IsPlatformSharedCluster(cluster) {
		return artifacts
	}
	ctx, cancel := context.WithTimeout(context.Background(), snapshotKnownBudget)
	defer cancel()

	refused := make(map[string]bool)
	owned := make(map[string][]string)
	var undecided []string
	for _, artifact := range artifacts {
		hash := artifact.GetClipHash()
		if verdict, held := p.snapshotDecisions.load(inventoryDecisionKey(nodeID, hash)); held {
			if verdict {
				refused[hash] = true
			}
			continue
		}
		undecided = append(undecided, hash)
	}
	settle := func(hash string, verdict bool) {
		p.snapshotDecisions.store(inventoryDecisionKey(nodeID, hash), verdict)
		if verdict {
			refused[hash] = true
		}
	}
	// Artifacts whose owner could not be read keep their last verdict, and are
	// left out when they have none.
	unread := func(hashes []string) {
		for _, hash := range hashes {
			if verdict, known := p.snapshotDecisions.last(inventoryDecisionKey(nodeID, hash)); !known || verdict {
				refused[hash] = true
			}
		}
	}
	for batch := range slices.Chunk(undecided, inventoryOwnerBatch) {
		rows, err := foghorndb.New(db).ListReportedArtifactOwners(ctx, foghorndb.ListReportedArtifactOwnersParams{
			NodeID: nodeID, ArtifactHashes: batch,
		})
		if err != nil {
			p.logger.WithError(err).WithField("node_id", nodeID).Warn("Reported artifacts whose owner could not be read are left out of the node's inventory")
			unread(batch)
			continue
		}
		for _, row := range rows {
			if row.Held {
				settle(row.ArtifactHash, false)
				continue
			}
			owned[row.TenantID] = append(owned[row.TenantID], row.ArtifactHash)
		}
	}
	for tenantID, hashes := range owned {
		entitled, known := p.reportClusterEntitled(ctx, cluster, tenantID, reportServe)
		if ctx.Err() != nil {
			unread(hashes)
			continue
		}
		if !known {
			continue
		}
		for _, hash := range hashes {
			settle(hash, !entitled)
		}
	}
	if len(refused) == 0 {
		return artifacts
	}
	kept := make([]*ipcpb.StoredArtifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		if !refused[artifact.GetClipHash()] {
			kept = append(kept, artifact)
		}
	}
	p.logger.WithFields(logging.Fields{
		"node_id": nodeID, "cluster_id": cluster, "refused": len(artifacts) - len(kept),
	}).Warn("Refusing reported artifacts of tenants the node's cluster may not serve")
	return kept
}

func inventoryDecisionKey(nodeID, artifactHash string) string {
	return "artifact\x1f" + nodeID + "\x1f" + artifactHash
}
