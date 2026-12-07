package main

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"strings"
)

// staleCopiesFixture gives the stale-copy sweeps one node holding staleCopiesTotal copies, of which only
// staleCopiesStale have gone unseen past the sweep threshold, plus staleCopiesOrphaned long-orphaned copies that
// sort before every live one by last_seen_at. A sweep that reads the node's whole inventory, or walks orphaned
// copies to reach live ones, reads far more rows than it returns.
type staleCopiesFixture struct{ name, node, tenant, prefix string }

const (
	staleCopiesTotal    = 1200
	staleCopiesStale    = 20
	staleCopiesOrphaned = 1200
)

func staleCopiesFixtureFor(id string) *staleCopiesFixture {
	switch id {
	case "foghorn:OrphanStaleReportedArtifactNodes", "foghorn:OrphanGloballyStaleArtifactNodes":
	default:
		return nil
	}
	rng := rand.New(rand.NewSource(int64(hashString("stale copies:" + id))))
	tenant := uuidFrom(rng)
	return &staleCopiesFixture{name: strings.TrimPrefix(id, "foghorn:"), node: "audit-stale-" + tenant[:8], tenant: tenant,
		prefix: strings.ReplaceAll(tenant, "-", "")[:16]}
}

// parameter binds the node the fixture populated; the global sweep takes no parameter.
func (f *staleCopiesFixture) parameter() string { return f.node }

func (f *staleCopiesFixture) setup(ctx context.Context, conn *sql.Conn) error {
	total := staleCopiesTotal + staleCopiesOrphaned
	if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.artifacts(artifact_hash, artifact_type, tenant_id)
SELECT $1 || lpad(i::text, 16, '0'), 'clip', $2::uuid FROM generate_series(1, $3) AS i`, f.prefix, f.tenant, total); err != nil {
		return fmt.Errorf("stale copies fixture artifacts: %w", err)
	}
	// Copies 1..staleCopiesStale are live but unseen for an hour; the rest of the live copies were seen a minute
	// ago; the orphaned copies were last seen a month ago.
	if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.artifact_nodes(artifact_hash, node_id, last_seen_at, is_orphaned)
SELECT $1 || lpad(i::text, 16, '0'), $2,
       CASE WHEN i <= $3 THEN NOW() - INTERVAL '1 hour'
            WHEN i <= $4 THEN NOW() - INTERVAL '1 minute'
            ELSE NOW() - INTERVAL '30 days' END,
       i > $4
FROM generate_series(1, $5) AS i`, f.prefix, f.node, staleCopiesStale, staleCopiesTotal, total); err != nil {
		return fmt.Errorf("stale copies fixture copies: %w", err)
	}
	return nil
}

func (f *staleCopiesFixture) verify(ctx context.Context, conn *sql.Conn) error {
	var live, orphaned int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE NOT is_orphaned), count(*) FILTER (WHERE is_orphaned)
FROM foghorn.artifact_nodes WHERE node_id = $1`, f.node).Scan(&live, &orphaned); err != nil {
		return err
	}
	if live+orphaned != staleCopiesTotal+staleCopiesOrphaned {
		return fmt.Errorf("stale copies fixture must hold %d copies on %s, got %d", staleCopiesTotal+staleCopiesOrphaned, f.node, live+orphaned)
	}
	if f.name == "OrphanStaleReportedArtifactNodes" && live != staleCopiesTotal-staleCopiesStale {
		return fmt.Errorf("node sweep must orphan exactly the %d stale copies, %d of %d remain live", staleCopiesStale, live, staleCopiesTotal)
	}
	return nil
}

var _ executionFixture = (*staleCopiesFixture)(nil)
