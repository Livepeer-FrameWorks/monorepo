//go:build schema_verify

package jobs

import (
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const unreachableTenant = "10000000-0000-0000-0000-0000000000ff"

// answerByName answers from the asset's (or its recording's) name; one tenant's
// choice cannot be read at all.
func answerByName(tenantID string, q *commodorepb.MediaRetentionQuestion) (*commodorepb.MediaRetentionAnswer, error) {
	if tenantID == unreachableTenant {
		return nil, status.Error(codes.Unavailable, "unreachable")
	}
	name := q.GetArtifactHash()
	if q.GetArtifactType() == "chapter" {
		name = q.GetRecordingHash()
	}
	switch {
	case strings.HasPrefix(name, "keep"):
		return &commodorepb.MediaRetentionAnswer{Known: true}, nil
	case strings.HasPrefix(name, "later"):
		return &commodorepb.MediaRetentionAnswer{Known: true, RetentionUntil: timestamppb.New(time.Now().Add(48 * time.Hour))}, nil
	case q.GetAnchorAt() == nil, strings.HasPrefix(name, "unknown"):
		return &commodorepb.MediaRetentionAnswer{}, nil
	}
	return confirmHorizon(tenantID, q)
}

// A horizon that passed deletes media only when the customer's choice confirms
// it; a chapter goes or stays with its recording.
func TestExpiryFollowsTheCustomersChoice_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	insert := func(tenant, hash, kind, origin string) {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, origin_type, ended_at, created_at, retention_until)
			VALUES ($1, $2, $3::uuid, 'stream', 'completed', NULLIF($4, ''), NOW() - INTERVAL '31 days', NOW() - INTERVAL '31 days', NOW() - INTERVAL '1 day')`, hash, kind, tenant, origin)
	}
	for _, name := range []string{"expired", "keep", "later", "unknown"} {
		insert(retentionTenant, name, "dvr", "")
		insert(retentionTenant, "c-"+name, "vod", "dvr_chapter")
		retentionExec(t, db, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, playback_artifact_hash)
			VALUES ($1, $2, 'window_sized_chapters', 3600, 1, 2, 'reclaimed', $3)`, "id-"+name, name, "c-"+name)
		insert(retentionTenant, name+"-clip", "clip", "")
	}
	insert(unreachableTenant, "other-tenant", "clip", "")
	retentionExec(t, db, `UPDATE foghorn.artifacts SET operator_retain_until = NOW() - INTERVAL '1 hour' WHERE artifact_hash = 'keep'`)

	NewRetentionJob(RetentionConfig{DB: db, Logger: logging.NewLogger()}).scan()
	var deleted int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM foghorn.artifacts WHERE status = 'deleted'`).Scan(&deleted); err != nil || deleted != 0 {
		t.Fatalf("%d artifacts expired without anybody to confirm the choice (%v)", deleted, err)
	}

	NewRetentionJob(RetentionConfig{DB: db, Logger: logging.NewLogger(), Choices: retentionChoiceFake(answerByName)}).scan()
	for hash, want := range map[string]struct {
		status, cause string
		until         string // past | later | none
	}{
		"expired": {"deleted", "retention", "past"}, "c-expired": {"deleted", "retention", "past"}, "expired-clip": {"deleted", "retention", "past"},
		"keep": {"completed", "", "none"}, "c-keep": {"completed", "", "none"}, "keep-clip": {"completed", "", "none"},
		"later": {"completed", "", "later"}, "c-later": {"completed", "", "later"}, "later-clip": {"completed", "", "later"},
		"unknown": {"completed", "", "past"}, "c-unknown": {"completed", "", "past"}, "unknown-clip": {"completed", "", "past"},
		"other-tenant": {"completed", "", "past"},
	} {
		var state string
		var cause sql.NullString
		var until sql.NullTime
		if err := db.QueryRowContext(t.Context(), `SELECT status, deletion_cause, retention_until FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&state, &cause, &until); err != nil {
			t.Fatal(err)
		}
		got := "none"
		if until.Valid {
			got = map[bool]string{true: "later", false: "past"}[until.Time.After(time.Now())]
		}
		if state != want.status || cause.String != want.cause || got != want.until {
			t.Errorf("%s = %s, cause %q, horizon %s; want %+v", hash, state, cause.String, got, want)
		}
	}
}

// An expired recording's folder leaves its edges at once, as after a customer's
// delete. A node that lost its copy is not asked, and a reference to another
// cell's recording is not this cell's to expire.
func TestExpiredRecordingIsDeletedFromItsNodes_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	insert := func(hash, kind string, pointer bool) {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, federated_pointer, ended_at, created_at, retention_until)
			VALUES ($1, $2, $3::uuid, 'stream', 'completed', $4, NOW() - INTERVAL '31 days', NOW() - INTERVAL '31 days', NOW() - INTERVAL '1 day')`, hash, kind, retentionTenant, pointer)
	}
	holds := func(hash, node, role string, orphaned bool) {
		retentionExec(t, db, `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, role, is_orphaned, last_seen_at) VALUES ($1, $2, $3, $4, NOW())`, hash, node, role, orphaned)
	}
	insert("expired", "dvr", false)
	holds("expired", "edge-1", "origin", false)
	holds("expired", "edge-2", "cache", false)
	holds("expired", "edge-gone", "cache", true)
	insert("keep", "dvr", false)
	holds("keep", "edge-1", "origin", false)
	insert("expired-pointer", "dvr", true)
	holds("expired-pointer", "edge-1", "origin", false)
	holds("expired-pointer", "edge-2", "cache", false)

	var sent []string
	job := NewRetentionJob(RetentionConfig{DB: db, Logger: logging.NewLogger(), Choices: retentionChoiceFake(answerByName)})
	job.sendDVRDelete = func(nodeID string, req *ipcpb.DVRDeleteRequest) error {
		var state string
		if err := db.QueryRowContext(t.Context(), `SELECT status FROM foghorn.artifacts WHERE artifact_hash = $1`, req.GetDvrHash()).Scan(&state); err != nil || state != "deleted" {
			t.Errorf("%s asked to delete %s while it is %q (%v)", nodeID, req.GetDvrHash(), state, err)
		}
		if req.GetRequestId() == "" {
			t.Error("delete without a request ID")
		}
		sent = append(sent, req.GetDvrHash()+"@"+nodeID)
		return errors.New("node not connected")
	}
	job.scan()
	sort.Strings(sent)
	if want := []string{"expired@edge-1", "expired@edge-2"}; !slices.Equal(sent, want) {
		t.Fatalf("deletes sent %v, want %v", sent, want)
	}
}

// The purge frees what somebody deleted and what the customer let expire. Media
// that retention deleted against the choice, or whose choice is unknown, stays,
// also when it was deleted before the cause was recorded.
func TestPurgeKeepsMediaExpiredAgainstTheChoice_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	// Rows as a release without deletion_cause left them: deleted 40 days ago.
	insert := func(tenant, hash, kind, origin, stream, deletedAgo string, until any) {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, origin_type, ended_at, created_at, updated_at, retention_until, backend_id)
			VALUES ($1, $2, $3::uuid, $4, 'deleted', NULLIF($5, ''), NOW() - INTERVAL '70 days', NOW() - INTERVAL '70 days', date_trunc('second', NOW()) - $6::interval, NOW() + $7::interval, 'backend')`,
			hash, kind, tenant, stream, origin, deletedAgo, until)
	}
	expired := "-40 days -1 hours"
	for _, name := range []string{"right", "keep", "later", "unknown"} {
		insert(retentionTenant, name, "dvr", "", name, "40 days", expired)
	}
	insert(unreachableTenant, "keep-unread", "clip", "", "s", "40 days", expired)
	// Requested deletions: by the horizon they never reached, or by the event.
	insert(retentionTenant, "keep-before-horizon", "clip", "", "s", "40 days", "5 days")
	insert(retentionTenant, "keep-requested", "dvr", "", "requested", "40 days", expired)
	retentionExec(t, db, `INSERT INTO foghorn.artifact_event_outbox (event_kind, tenant_id, artifact_id) VALUES ('artifact_deleted', $1::uuid, 'keep-requested')`, retentionTenant)
	retentionExec(t, db, `UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision`)

	// purge runs without storage: a row leaves the listing's scope only when the
	// cleaner accepted it, so the listing itself is what is asserted.
	job := NewPurgeDeletedJob(PurgeDeletedConfig{
		DB: db, Logger: logging.NewLogger(), RetentionAge: 30 * 24 * time.Hour, Choices: retentionChoiceFake(answerByName),
		Cleaner: &artifacts.Cleaner{LocalCluster: "cell", LocalBackendID: "backend", S3: &fakeS3{}},
	})
	job.purgeArtifactBytesAndRows(t.Context())
	stays := map[string]string{
		"keep": "keep", "later": "keep", "unknown": "", "keep-unread": "",
	}
	rows, err := db.QueryContext(t.Context(), `SELECT artifact_hash, COALESCE(purge_verdict, '') FROM foghorn.artifacts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var hash, verdict string
		if err := rows.Scan(&hash, &verdict); err != nil {
			t.Fatal(err)
		}
		got[hash] = verdict
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for hash, verdict := range stays {
		if have, ok := got[hash]; !ok || have != verdict {
			t.Errorf("%s: present %t, verdict %q; want it kept with verdict %q", hash, ok, have, verdict)
		}
	}
	for hash := range got {
		if _, ok := stays[hash]; !ok {
			t.Errorf("%s was not purged", hash)
		}
	}
}
