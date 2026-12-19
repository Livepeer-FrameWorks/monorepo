//go:build schema_verify

package commodoredb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestResolveMediaDownloadTarget_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const (
		tenant      = "11000000-0000-0000-0000-000000000001"
		other       = "11000000-0000-0000-0000-000000000002"
		user        = "21000000-0000-0000-0000-000000000001"
		stream      = "31000000-0000-0000-0000-000000000001"
		otherStream = "31000000-0000-0000-0000-000000000002"
	)
	for _, statement := range []string{
		`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title)
		 VALUES ('` + stream + `', '` + tenant + `', '` + user + `', 'download-key', 'download-play', 'download-live', 'Friday Show'),
		        ('` + otherStream + `', '` + other + `', '` + user + `', 'other-key', 'other-play', 'other-live', 'Other Show')`,
		`INSERT INTO commodore.clips (tenant_id, user_id, stream_id, clip_hash, internal_name, playback_id, title, start_time, duration)
		 VALUES ('` + tenant + `', '` + user + `', '` + stream + `', 'download-clip', 'download-clip-internal', 'download-clip-play', 'Goal', 1766093400000, 90000)`,
		`INSERT INTO commodore.dvr_chapter_playback (chapter_id, tenant_id, playback_id, artifact_hash)
		 VALUES ('download-chapter-id', '` + tenant + `', 'ChapterPlay', 'download-chapter'),
		        ('foreign-chapter-id', '` + other + `', 'ForeignPlay', 'foreign-chapter')`,
		`INSERT INTO commodore.vod_assets (tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, title, filename, origin_type, library_visible)
		 VALUES ('` + tenant + `', '` + user + `', '` + stream + `', 'download-chapter', 'download-chapter-internal', 'ChapterPlay', 'DVR chapter', 'dvr-chapter-x.mkv', 'dvr_chapter', false),
		        ('` + other + `', '` + user + `', '` + otherStream + `', 'foreign-chapter', 'foreign-chapter-internal', 'ForeignPlay', 'DVR chapter', 'f.mkv', 'dvr_chapter', false),
		        ('` + tenant + `', '` + user + `', NULL, 'download-upload', 'download-upload-internal', 'upload-play', NULL, 'phone.mov', NULL, true)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	q := New(db)
	for _, test := range []struct {
		identifier, kind, hash, title, filename, streamTitle string
		startsAtMs, durationMs                               int64
	}{
		{"download-clip", "clip", "download-clip", "Goal", "", "Friday Show", 1766093400000, 90000},
		{"chapterplay", "chapter", "download-chapter", "", "", "Friday Show", 0, 0},
		{"download-chapter", "chapter", "download-chapter", "", "", "Friday Show", 0, 0},
		{"download-upload", "vod", "download-upload", "", "phone.mov", "", 0, 0},
	} {
		row, err := q.ResolveMediaDownloadTarget(ctx, ResolveMediaDownloadTargetParams{Identifier: test.identifier, TenantID: tenant})
		if err != nil {
			t.Fatalf("%s: %v", test.identifier, err)
		}
		if row.Kind != test.kind || row.ArtifactHash != test.hash || row.Title != test.title || row.Filename != test.filename ||
			row.StreamTitle != test.streamTitle || row.StartsAtMs != test.startsAtMs || row.DurationMs != test.durationMs {
			t.Fatalf("%s resolved to %+v", test.identifier, row)
		}
	}
	for _, identifier := range []string{"foreign-chapter", "ForeignPlay", "download-play", "missing"} {
		if _, err := q.ResolveMediaDownloadTarget(ctx, ResolveMediaDownloadTargetParams{Identifier: identifier, TenantID: tenant}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s must not resolve for the tenant: %v", identifier, err)
		}
	}
}
