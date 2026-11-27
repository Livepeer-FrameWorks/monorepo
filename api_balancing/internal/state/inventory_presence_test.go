package state

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// presenceRepo stamps when each node's copies were last made present durably, by a full write or a
// presence refresh. Full writes take fullWriteCost, as a large inventory does on a distributed engine.
type presenceRepo struct {
	tripleWriteArtifactRepo
	fullWriteCost time.Duration
	mu            sync.Mutex
	lastSeen      map[string]time.Time
}

func (r *presenceRepo) stamp(nodeID string) {
	r.mu.Lock()
	r.lastSeen[nodeID] = time.Now()
	r.mu.Unlock()
}

func (r *presenceRepo) WriteNodeInventory(_ context.Context, nodeID string, records []ArtifactRecord) (NodeInventoryWrite, error) {
	time.Sleep(r.fullWriteCost)
	r.stamp(nodeID)
	return NodeInventoryWrite{Present: len(records)}, nil
}

func (r *presenceRepo) RefreshNodeArtifactPresence(_ context.Context, nodeID string, records []ArtifactRecord) (NodeInventoryWrite, error) {
	r.stamp(nodeID)
	return NodeInventoryWrite{Present: len(records)}, nil
}

func (r *presenceRepo) RaiseNodeArtifactStats(_ context.Context, _ string, _ []ArtifactRecord) error {
	return nil
}

func (r *presenceRepo) oldest(now time.Time) (string, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var node string
	var age time.Duration
	for n, at := range r.lastSeen {
		if a := now.Sub(at); a > age {
			node, age = n, a
		}
	}
	return node, age
}

// Presence refresh keeps every reporting node's copies fresh while other nodes' full writes are slow:
// the refresh of an unchanged inventory never waits behind other nodes' writes, so a node's copies age
// at most one refresh interval plus the node's own write. In production that is 30 s plus the 30 s
// write deadline, inside the 90 s after which relay and federation stop treating an origin copy as
// live. The write lane is kept saturated by re-verifying every node every few hundred milliseconds.
func TestInventoryPresenceRefreshNeverWaitsBehindFullWrites(t *testing.T) {
	prevRefresh, prevFull := presenceRefreshInterval, fullRefreshInterval
	presenceRefreshInterval, fullRefreshInterval = 100*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { presenceRefreshInterval, fullRefreshInterval = prevRefresh, prevFull })

	const nodes = 30
	repo := &presenceRepo{fullWriteCost: 300 * time.Millisecond, lastSeen: make(map[string]time.Time)}
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()

	report := func(seq int64) {
		for i := 0; i < nodes; i++ {
			w.submit(fmt.Sprintf("node-%02d", i), inventoryJobAt(seq, "vod-a", "vod-b", "clip-c"))
		}
	}
	report(1)
	// Every node's first full write lands before presence is measured.
	deadline := time.Now().Add(10 * time.Second)
	for {
		repo.mu.Lock()
		written := len(repo.lastSeen)
		repo.mu.Unlock()
		if written == nodes {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d nodes written after 10s", written, nodes)
		}
		report(1)
		time.Sleep(20 * time.Millisecond)
	}

	maxAge := presenceRefreshInterval + repo.fullWriteCost + 50*time.Millisecond
	var worst time.Duration
	var worstNode string
	for seq, end := int64(2), time.Now().Add(4*time.Second); time.Now().Before(end); seq++ {
		report(seq)
		time.Sleep(25 * time.Millisecond)
		if node, age := repo.oldest(time.Now()); age > worst {
			worst, worstNode = age, node
		}
	}
	if worst > maxAge {
		t.Fatalf("node %s went %s without a presence refresh while reporting an unchanged inventory (want <= %s)",
			worstNode, worst.Round(time.Millisecond), maxAge)
	}
}

func (r *presenceRepo) WarmNodeArtifactPresence(_ context.Context, nodeID string, records []ArtifactRecord) (int, error) {
	r.stamp(nodeID)
	return len(records), nil
}

// A replica that takes over nodes after a failover has no memo for any of them, so each node's first
// snapshot is written in full, and the full writes of many nodes queue behind each other. Their copies
// were fresh when the previous replica lost them; the new replica keeps them fresh while that backlog
// drains, so no copy ages past one refresh interval plus its node's own write.
func TestInventoryPresenceSurvivesAFailoverBacklog(t *testing.T) {
	prevRefresh, prevFull := presenceRefreshInterval, fullRefreshInterval
	presenceRefreshInterval, fullRefreshInterval = 100*time.Millisecond, time.Hour
	t.Cleanup(func() { presenceRefreshInterval, fullRefreshInterval = prevRefresh, prevFull })

	const nodes = 30
	repo := &presenceRepo{fullWriteCost: 300 * time.Millisecond, lastSeen: make(map[string]time.Time)}
	// The previous replica refreshed every copy just before the failover.
	for i := 0; i < nodes; i++ {
		repo.lastSeen[fmt.Sprintf("node-%02d", i)] = time.Now()
	}
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()

	maxAge := presenceRefreshInterval + repo.fullWriteCost + 50*time.Millisecond
	var worst time.Duration
	var worstNode string
	// The full-write backlog is 30 x 300 ms over two workers, about 4.5 s.
	for seq, end := int64(1), time.Now().Add(3*time.Second); time.Now().Before(end); seq++ {
		for i := 0; i < nodes; i++ {
			w.submit(fmt.Sprintf("node-%02d", i), inventoryJobAt(seq, "vod-a", "vod-b", "clip-c"))
		}
		time.Sleep(25 * time.Millisecond)
		if node, age := repo.oldest(time.Now()); age > worst {
			worst, worstNode = age, node
		}
	}
	if worst > maxAge {
		t.Fatalf("node %s went %s without a presence refresh while its first full write waited behind the failover backlog (want <= %s)",
			worstNode, worst.Round(time.Millisecond), maxAge)
	}
}
