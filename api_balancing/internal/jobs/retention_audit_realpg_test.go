//go:build schema_verify

package jobs

import (
	"fmt"
	"maps"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// The audit names media whose horizon is not the customer's choice, media that
// retention deleted against it and media whose choice is unknown, page by page
// and per customer. Media kept as chosen, freed or deleted on request is not
// listed.
func TestRetentionAuditFindsDifferences_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	insert := func(tenant, hash, kind, origin, state, cause, verdict string) {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, origin_type, deletion_cause, purge_verdict, ended_at, created_at, retention_until)
			VALUES ($1, $2, $3::uuid, 'stream', $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), NOW() - INTERVAL '10 days', NOW() - INTERVAL '11 days', NOW() + INTERVAL '20 days')`,
			hash, kind, tenant, state, origin, cause, verdict)
	}
	for _, name := range []string{"right", "keep", "later"} {
		insert(retentionTenant, name, "dvr", "", "completed", "", "")
		insert(retentionTenant, "c-"+name, "vod", "dvr_chapter", "ready", "", "")
		retentionExec(t, db, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, playback_artifact_hash)
			VALUES ($1, $2, 'window_sized_chapters', 3600, 1, 2, 'reclaimed', $3)`, "id-"+name, name, "c-"+name)
	}
	insert(retentionTenant, "c-lost", "vod", "dvr_chapter", "ready", "", "")
	insert(retentionTenant, "keep-gone", "dvr", "", "deleted", "retention", "")
	insert(retentionTenant, "keep-held", "clip", "", "deleted", "retention", "keep")
	insert(retentionTenant, "keep-freed", "clip", "", "deleted", "retention", "purge")
	insert(retentionTenant, "keep-asked", "clip", "", "deleted", "other", "")
	insert(retentionTenant, "keep-live", "dvr", "", "recording", "", "")
	insert(retentionTenant, "keep-forever", "clip", "", "ready", "", "")
	retentionExec(t, db, `UPDATE foghorn.artifacts SET retention_until = NULL WHERE artifact_hash = 'keep-forever'`)
	insert(unreachableTenant, "other-tenant", "clip", "", "ready", "", "")
	for n := range retentionChoicePage {
		insert(retentionTenant, fmt.Sprintf("m-%03d", n), "clip", "", "ready", "", "")
	}

	audit := func(tenant string) (map[string]string, int) {
		t.Helper()
		got, checked := map[string]string{}, 0
		for after, pages := "", 0; ; pages++ {
			found, n, next, err := AuditRetention(t.Context(), db, retentionChoiceFake(answerByName), logging.NewLogger(), tenant, after)
			if err != nil || pages > 3 {
				t.Fatalf("page %d: %v", pages, err)
			}
			checked += n
			for _, m := range found {
				chosen := "unknown"
				if m.Known {
					chosen = "forever"
					if m.ChosenUntil.Valid {
						chosen = "dated"
					}
				}
				got[m.ArtifactHash] = m.ArtifactType + " " + m.Status.String + " " + chosen
			}
			if after = next; after == "" {
				return got, checked
			}
		}
	}
	mine := map[string]string{
		"keep": "dvr completed forever", "c-keep": "chapter ready forever", "later": "dvr completed dated", "c-later": "chapter ready dated",
		"c-lost": "chapter ready unknown", "keep-gone": "dvr deleted forever", "keep-held": "clip deleted forever",
	}
	all := maps.Clone(mine)
	all["other-tenant"] = "clip ready unknown"
	theirs := map[string]string{"other-tenant": "clip ready unknown"}
	for _, want := range []struct {
		tenant  string
		found   map[string]string
		checked int
	}{{"", all, retentionChoicePage + 10}, {retentionTenant, mine, retentionChoicePage + 9}, {unreachableTenant, theirs, 1}} {
		if got, checked := audit(want.tenant); !maps.Equal(got, want.found) || checked != want.checked {
			t.Errorf("audit of %q: %d checked, %v; want %d, %v", want.tenant, checked, got, want.checked, want.found)
		}
	}
}
