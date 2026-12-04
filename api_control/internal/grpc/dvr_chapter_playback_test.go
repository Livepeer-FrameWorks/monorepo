package grpc

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/sirupsen/logrus"
)

// MintChapterPlaybackID is idempotent on (tenant_id, chapter_id) — the SQL uses
// ON CONFLICT DO UPDATE … RETURNING playback_id, so retries return
// the existing opaque playback key even when the caller passes a freshly-
// generated one.
func TestMintChapterPlaybackID_IdempotentOnChapterID(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// Tombstone guard: under the per-artifact advisory lock, the chapter's marker check misses (not
	// deleted), so registration proceeds inside the same transaction as the upserts.
	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WithArgs("tenant-1:vod:artifact-aaa").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT deletion_revision FROM commodore\.artifact_catalog_tombstones .* FOR UPDATE`).
		WithArgs("tenant-1", "artifact-aaa").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`INSERT INTO commodore\.dvr_chapter_playback`).
		WithArgs("chap-1", "tenant-1", sqlmock.AnyArg(), "artifact-aaa", "dvr-parent-aaa").
		WillReturnRows(sqlmock.NewRows([]string{"playback_id"}).AddRow("pb_existing_chapter"))
	// The chapter copies its recording's policy, so the stream and then the
	// recording are held against a concurrent policy change.
	mock.ExpectExec(`FROM commodore\.streams AS stream[\s\S]*FOR SHARE`).
		WithArgs("tenant-1", "dvr-parent-aaa").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`FROM commodore\.dvr_recordings[\s\S]*FOR SHARE`).
		WithArgs("tenant-1", "dvr-parent-aaa").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO commodore\.vod_assets`).
		WithArgs(sqlmock.AnyArg(), "artifact-aaa", "artifact-aaa", "pb_existing_chapter",
			"DVR chapter", "", "chapter.mkv", "video/x-matroska", "cluster-1", "", "chap-1", "tenant-1", "dvr-parent-aaa").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.MintChapterPlaybackID(serviceCtx(), &commodorepb.MintChapterPlaybackIDRequest{
		ChapterId:       "chap-1",
		TenantId:        "tenant-1",
		ArtifactHash:    "artifact-aaa",
		UserId:          "user-1",
		Filename:        "chapter.mkv",
		OriginClusterId: "cluster-1",
		StreamId:        "stream-1",
		DvrHash:         "dvr-parent-aaa",
	})
	if err != nil {
		t.Fatalf("MintChapterPlaybackID: %v", err)
	}
	if resp.GetPlaybackId() != "pb_existing_chapter" {
		t.Fatalf("expected existing playback id, got %q", resp.GetPlaybackId())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
}

func TestMintChapterPlaybackID_RejectsMissingArgs(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	server := &CommodoreServer{db: db, logger: logrus.New()}

	cases := []*commodorepb.MintChapterPlaybackIDRequest{
		{TenantId: "t", ArtifactHash: "a"},
		{ChapterId: "c", ArtifactHash: "a"},
		{ChapterId: "c", TenantId: "t"},
		{ChapterId: "c", TenantId: "t", ArtifactHash: "a"},
	}
	for _, req := range cases {
		if _, err := server.MintChapterPlaybackID(serviceCtx(), req); err == nil {
			t.Fatalf("expected error for %+v", req)
		}
	}
}

// Roundtrip — mint stores (chapter_id, tenant, artifact_hash, playback_id),
// resolve returns that same tuple back. The lookup is case-insensitive on
// playback_id since it's CITEXT.
func TestResolveChapterPlaybackID_Roundtrip(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`ResolveChapterByPlaybackID`).
		WithArgs("pb_existing_chapter").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "tenant_id", "artifact_hash"}).
			AddRow("chap-1", "tenant-1", "artifact-aaa"))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.ResolveChapterPlaybackID(context.Background(), &commodorepb.ResolveChapterPlaybackIDRequest{
		PlaybackId: "pb_existing_chapter",
	})
	if err != nil {
		t.Fatalf("ResolveChapterPlaybackID: %v", err)
	}
	if !resp.GetFound() {
		t.Fatal("expected Found=true")
	}
	if resp.GetChapterId() != "chap-1" || resp.GetTenantId() != "tenant-1" || resp.GetArtifactHash() != "artifact-aaa" {
		t.Fatalf("unexpected: %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
}

func TestResolveChapterPlaybackID_NotFoundReturnsFoundFalse(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`ResolveChapterByPlaybackID`).
		WithArgs("pb_missing").
		WillReturnRows(sqlmock.NewRows([]string{"chapter_id", "tenant_id", "artifact_hash"}))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.ResolveChapterPlaybackID(context.Background(), &commodorepb.ResolveChapterPlaybackIDRequest{
		PlaybackId: "pb_missing",
	})
	if err != nil {
		t.Fatalf("ResolveChapterPlaybackID unexpected error: %v", err)
	}
	if resp.GetFound() {
		t.Fatal("expected Found=false for unknown playback id")
	}
}
