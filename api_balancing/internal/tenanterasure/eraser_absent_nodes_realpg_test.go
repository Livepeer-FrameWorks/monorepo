//go:build schema_verify

package tenanterasure

import (
	"context"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// madeAt is the hash of an artifact made at the time.
func madeAt(at time.Time) string { return at.UTC().Format("20060102150405") + "aabbccddeeff0011" }

// settledCell is a cell with one artifact that every reachable node dropped and
// the catalog acknowledged. edge-3 is offline.
func settledCell(t *testing.T, hash string, prepare func(*cell)) *cell {
	t.Helper()
	c := newCell(t)
	c.Nodes = func() (map[string]string, error) {
		return map[string]string{"edge-1": "cluster-a", "edge-2": "cluster-a", "edge-3": "cluster-a"}, nil
	}
	c.offline["edge-3"] = true
	c.artifact(t, hash, "vod", erasedTenant)
	prepare(c)
	c.pass(t)
	c.acknowledge(t)
	return c
}

func (c *cell) neverConnected(t *testing.T) {
	t.Helper()
	mustExec(t, c.db, `DELETE FROM foghorn.node_control_fence_counter WHERE node_id = 'edge-3'`)
	c.unreported = []string{"edge-3"}
}

// A node that never connected cannot have a copy. Every reason to doubt that
// keeps the erasure waiting for it.
func TestErasureSkipsNodesThatNeverConnected_RealPG(t *testing.T) {
	now := time.Now()
	since := func(at any) func(*testing.T, *cell) {
		return func(t *testing.T, c *cell) {
			mustExec(t, c.db, `INSERT INTO foghorn.node_connection_record (complete_since) VALUES ($1)`, at)
		}
	}
	for name, test := range map[string]struct {
		hash  string
		doubt func(*testing.T, *cell)
		waits bool
	}{
		"never connected": {hash: "video"},
		"connected before": {hash: "video", waits: true, doubt: func(t *testing.T, c *cell) {
			mustExec(t, c.db, `INSERT INTO foghorn.node_control_fence_counter (node_id, value) VALUES ('edge-3', 4503599627370496)`)
		}},
		"a cell reported it, or Quartermaster is too old to say": {hash: "video", waits: true, doubt: func(_ *testing.T, c *cell) { c.unreported = nil }},
		"has a copy of the account on record": {hash: "video", waits: true, doubt: func(t *testing.T, c *cell) {
			mustExec(t, c.db, `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id) VALUES ('video', 'edge-3')`)
		}},
		"Quartermaster is away": {hash: "video", waits: true, doubt: func(_ *testing.T, c *cell) {
			c.Terminal = func(context.Context, []string) (*quartermasterpb.ListTerminalNodesResponse, error) {
				return nil, context.DeadlineExceeded
			}
		}},
		"artifact younger than the record": {hash: madeAt(now.Add(-time.Hour)), doubt: since(now.Add(-2 * time.Hour))},
		"artifact older than the record":   {hash: madeAt(now.Add(-2 * time.Hour)), waits: true, doubt: since(now.Add(-time.Hour))},
		"artifact of unknown age":          {hash: "video", waits: true, doubt: since(now.Add(-24 * time.Hour))},
		"record incomplete":                {hash: madeAt(now), waits: true, doubt: since("infinity")},
		"database restored after the artifact": {hash: madeAt(now.Add(-time.Hour)), waits: true, doubt: func(t *testing.T, c *cell) {
			mustExec(t, c.db, `INSERT INTO foghorn.media_authority_restore_fence (singleton) VALUES (TRUE)`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := settledCell(t, test.hash, func(c *cell) {
				c.neverConnected(t)
				if test.doubt != nil {
					test.doubt(t, c)
				}
			})
			if test.waits {
				expect(t, c.pass(t), "edge_copy edge-3", "artifact_purge")
			} else {
				expect(t, c.pass(t), "upload")
			}
			expect(t, c.unconfirmed)
		})
	}
}

// A node that left before the artifact existed is not named. One that can have
// had it is written off.
func TestErasureNamesOnlyNodesThatLeftAfterTheArtifact_RealPG(t *testing.T) {
	made := time.Now().Add(-time.Hour)
	for name, test := range map[string]struct {
		leftAt     time.Time
		hash       string
		holds      bool
		writtenOff bool
	}{
		"left before":                 {leftAt: made.Add(-time.Hour)},
		"left before, copy on record": {leftAt: made.Add(-time.Hour), holds: true, writtenOff: true},
		"left just before":            {leftAt: made.Add(-time.Minute), writtenOff: true},
		"left after":                  {leftAt: made.Add(time.Minute), writtenOff: true},
		"left at an unknown time":     {writtenOff: true},
		"artifact of unknown age":     {leftAt: made.Add(-time.Hour), hash: "video", writtenOff: true},
	} {
		t.Run(name, func(t *testing.T) {
			if test.hash == "" {
				test.hash = madeAt(made)
			}
			c := settledCell(t, test.hash, func(c *cell) {
				c.left = []string{"edge-3"}
				if !test.leftAt.IsZero() {
					c.leftAt = map[string]time.Time{"edge-3": test.leftAt}
				}
				if test.holds {
					mustExec(t, c.db, `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id) VALUES ($1, 'edge-3')`, test.hash)
				}
			})
			expect(t, c.pass(t), "upload")
			if test.writtenOff {
				expect(t, c.unconfirmed, "edge_copy edge-3")
			} else {
				expect(t, c.unconfirmed)
			}
		})
	}
}

// A chapter's hash carries no time; its recording's does.
func TestErasureDatesAChapterByItsRecording_RealPG(t *testing.T) {
	made := time.Now().Add(-time.Hour)
	recording := madeAt(made)
	const chapter = "9b1f0c2d3e4f5a6b7c8d9e0f1a2b3c4d"
	c := settledCell(t, recording, func(c *cell) {
		c.artifact(t, chapter, "vod", erasedTenant)
		mustExec(t, c.db, `UPDATE foghorn.artifacts SET origin_type = 'dvr_chapter', origin_id = 'chapter-1' WHERE artifact_hash = $1`, chapter)
		mustExec(t, c.db, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, source_omitted_sequences) VALUES ('chapter-1', $1, 'fixed_interval', 1, 2, '{}')`, recording)
		c.left, c.leftAt = []string{"edge-3"}, map[string]time.Time{"edge-3": made.Add(-time.Hour)}
	})
	expect(t, c.pass(t), "upload")
	expect(t, c.unconfirmed)
}

// The erasure of the account that owns a node must not make the node look as if
// it never connected: it can still have copies of other accounts.
func TestErasureKeepsTheRecordThatANodeConnected_RealPG(t *testing.T) {
	c := newCell(t)
	mustExec(t, c.db, `INSERT INTO foghorn.node_admissions (canonical_node_id, fingerprint_sha256, public_key_ed25519, tenant_id, cluster_id, validated_at, valid_until)
		VALUES ('edge-3', decode(repeat('ab', 32), 'hex'), decode(repeat('cd', 32), 'hex'), $1, 'cluster-a', NOW(), NOW() + INTERVAL '1 day')`, otherTenant)
	registry, err := erasure.Load("foghorn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = erasure.Erase(t.Context(), c.db, registry, erasure.Request{TenantID: otherTenant}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.node_admissions`); n != 0 {
		t.Fatalf("%d admissions of the erased account left", n)
	}
	if n := count(t, c.db, `SELECT count(*) FROM foghorn.node_control_fence_counter WHERE node_id = 'edge-3'`); n != 1 {
		t.Error("the node looks as if it never connected")
	}
}

// A database that ran a release before v0.3.0 misses connections from then.
func TestMigrationDatesTheConnectionRecord_RealPG(t *testing.T) {
	migration, err := dbsql.Content.ReadFile("migrations/foghorn/v0.3.26/expand/014_node_connection_record.sql")
	if err != nil {
		t.Fatal(err)
	}
	const complete, fromNow, unknown = "no row", "from now", "unknown"
	for name, test := range map[string]struct{ prepare, want string }{
		"created by a CLI":                 {`UPDATE public._schema_baseline SET created_release = 'v0.3.24'`, complete},
		"created by a CLI, then restored":  {`UPDATE public._schema_baseline SET created_release = 'v0.3.24'; INSERT INTO foghorn.media_authority_restore_fence DEFAULT VALUES`, fromNow},
		"baseline of unknown origin":       {`UPDATE public._schema_baseline SET created_release = NULL`, fromNow},
		"upgraded from v0.2.96":            {`UPDATE public._schema_baseline SET floor = 'v0.2.96'`, fromNow},
		"v0.2.96 can still register edges": {`UPDATE public._schema_baseline SET floor = 'v0.2.96'; CREATE SEQUENCE foghorn.node_control_fence_seq`, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			db := openCellDatabase(t)
			mustExec(t, db, `DROP TRIGGER restart_node_connection_record ON foghorn.media_authority_restore_fence; DROP TABLE foghorn.node_connection_record; `+test.prepare)
			for range 2 {
				mustExec(t, db, string(migration))
				got := complete
				if count(t, db, `SELECT count(*) FROM foghorn.node_connection_record WHERE complete_since = 'infinity'`) == 1 {
					got = unknown
				} else if count(t, db, `SELECT count(*) FROM foghorn.node_connection_record WHERE complete_since > NOW() - INTERVAL '1 minute'`) == 1 {
					got = fromNow
				}
				if got != test.want {
					t.Errorf("record = %s, want %s", got, test.want)
				}
			}
		})
	}
}
