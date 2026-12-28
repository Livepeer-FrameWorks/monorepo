package grpc

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	policyTestRecordingID   = "50000000-0000-4000-8000-000000000001"
	policyTestRecordingHash = "dvrhash00000000000000000000001"
	policyTestStreamID      = "30000000-0000-4000-8000-000000000001"
)

var dvrRecordingColumns = []string{
	"id", "dvr_hash", "internal_name", "stream_id", "title", "playback_id", "created_at", "updated_at",
	"retention_until", "retention_source", "size_bytes", "duration", "started_at", "ended_at",
	"lifecycle_status", "storage_location", "storage_cluster_id", "origin_cluster_id", "sync_status", "is_synced",
	"error_message", "has_thumbnails", "thumbnail_serving_cluster_id",
}

func dvrRecordingRow(id, hash, internalName string) *sqlmock.Rows {
	return sqlmock.NewRows(dvrRecordingColumns).AddRow(
		id, hash, internalName, policyTestStreamID, "Recording", "DVRPlayback", nil, nil,
		nil, nil, nil, nil, nil, nil, "completed", nil, nil, nil, nil, nil, nil, false, nil)
}

// jsonArg matches a JSON text argument equal to want.
type jsonArg struct{ want any }

func (m jsonArg) Match(v driver.Value) bool {
	text, ok := v.(string)
	if !ok {
		return false
	}
	var got any
	if json.Unmarshal([]byte(text), &got) != nil {
		return false
	}
	want, err := json.Marshal(m.want)
	if err != nil {
		return false
	}
	var wantDecoded any
	_ = json.Unmarshal(want, &wantDecoded)
	return reflect.DeepEqual(got, wantDecoded)
}

// serviceEventArg decodes the service-event outbox payload and hands it to check.
type serviceEventArg struct {
	check func(*ipcpb.ServiceEvent) error
	err   *error
}

func (m serviceEventArg) Match(v driver.Value) bool {
	text, ok := v.(string)
	if !ok {
		return false
	}
	var event ipcpb.ServiceEvent
	if err := protojson.Unmarshal([]byte(text), &event); err != nil {
		*m.err = err
		return false
	}
	if err := m.check(&event); err != nil {
		*m.err = err
		return false
	}
	return true
}

func expectServiceEventPayload(mock sqlmock.Sqlmock, eventType string, check func(*ipcpb.ServiceEvent) error) *error {
	var mismatch error
	mock.ExpectQuery(`INSERT INTO commodore\.service_event_outbox`).
		WithArgs(sqlmock.AnyArg(), eventType, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			serviceEventArg{check: check, err: &mismatch}).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("evt-1"))
	return &mismatch
}

// expectRecordingPolicyChange expects the writes of one recording change whose
// recording has the given chapters.
func expectRecordingPolicyChange(mock sqlmock.Sqlmock, target string, chapters []string) {
	mock.ExpectQuery(`(?s)UPDATE commodore\.dvr_recordings AS dvr.*RETURNING dvr\.dvr_hash, dvr\.id`).
		WithArgs(false, sqlmock.AnyArg(), sqlmock.AnyArg(), target, testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"dvr_hash", "id"}).AddRow(policyTestRecordingHash, policyTestRecordingID))
	rows := sqlmock.NewRows([]string{"artifact_hash"})
	for _, chapter := range chapters {
		rows.AddRow(chapter)
	}
	mock.ExpectQuery(`(?s)FROM commodore\.dvr_chapter_playback.*WHERE dvr_hash = ANY`).
		WithArgs(testTenantID, sqlmock.AnyArg()).
		WillReturnRows(rows)
	if len(chapters) > 0 {
		mock.ExpectExec(`(?s)UPDATE commodore\.vod_assets.*origin_type = 'dvr_chapter'`).
			WillReturnResult(sqlmock.NewResult(0, int64(len(chapters))))
	}
}

func publicPolicyRequest() *commodorepb.SetPlaybackPolicyRequest {
	return &commodorepb.SetPlaybackPolicyRequest{Type: "public"}
}

// A recording change, by ID or by dvr_hash, writes the recording and its
// chapters, invalidates exactly the recording's dvr+ session name, refreshes
// the recording's media authority and records one DVR playback_policy_changed
// event.
func TestSetPlaybackPolicy_RecordingTarget(t *testing.T) {
	for _, target := range []string{policyTestRecordingID, policyTestRecordingHash} {
		t.Run(target, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()

			mock.ExpectBegin()
			expectRecordingPolicyChange(mock, target, []string{"chapter-a", "chapter-b"})
			mock.ExpectQuery(`(?s)FROM commodore\.dvr_recordings d.*d\.dvr_hash=\$2`).
				WithArgs(testTenantID, policyTestRecordingID).
				WillReturnRows(dvrRecordingRow(policyTestRecordingID, policyTestRecordingHash, "dvr-internal"))
			mock.ExpectQuery(`INSERT INTO commodore\.playback_policy_invalidation_outbox`).
				WithArgs(testTenantID, "policy_change", jsonArg{want: []string{"dvr+dvr-internal"}}).
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("outbox-1"))
			mock.ExpectExec(`SELECT commodore\.enqueue_media_authority_obligation`).
				WithArgs("event", "media_object:artifact:"+policyTestRecordingID, "artifact", testTenantID,
					"media_object:dvr:"+policyTestRecordingID+":playback_policy_changed", "commodore", "playback-policy:outbox-1",
					sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mismatch := expectServiceEventPayload(mock, eventPlaybackPolicyChanged, func(event *ipcpb.ServiceEvent) error {
				artifact := event.GetArtifactEvent()
				if artifact.GetArtifactType() != ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR || artifact.GetArtifactId() != policyTestRecordingHash ||
					artifact.GetStreamId() != policyTestStreamID || artifact.GetStatus() != "public" {
					return fmt.Errorf("artifact event = %+v", artifact)
				}
				return nil
			})
			mock.ExpectCommit()

			req := publicPolicyRequest()
			req.DvrRecordingId = target
			resp, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), req)
			if err != nil {
				t.Fatalf("SetPlaybackPolicy: %v (payload mismatch: %v)", err, *mismatch)
			}
			if resp.GetDvrRecordingId() != policyTestRecordingHash || resp.GetRequiresAuth() {
				t.Fatalf("response = %+v", resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet: %v", err)
			}
		})
	}
}

// Another tenant's recording and a deleted recording match no row of the
// tenant-scoped, deletion-guarded update and return NotFound without a commit.
func TestSetPlaybackPolicy_RecordingNotFound(t *testing.T) {
	for _, name := range []string{"other tenant", "deleted"} {
		t.Run(name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()

			mock.ExpectBegin()
			mock.ExpectQuery(`(?s)UPDATE commodore\.dvr_recordings AS dvr.*tenant_id = \$5::uuid.*<> 'deleted'.*artifact_catalog_tombstones`).
				WithArgs(false, sqlmock.AnyArg(), sqlmock.AnyArg(), policyTestRecordingHash, testTenantID).
				WillReturnError(sql.ErrNoRows)
			mock.ExpectRollback()

			_, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), &commodorepb.SetPlaybackPolicyRequest{
				DvrRecordingId: policyTestRecordingHash, Type: "public",
			})
			wantCode(t, err, codes.NotFound)
			if !strings.Contains(status.Convert(err).Message(), "dvr_recording") {
				t.Fatalf("message = %q, want it to name dvr_recording", status.Convert(err).Message())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet: %v", err)
			}
		})
	}
}

// apply_to_existing_media belongs to a stream change; any other target is
// rejected before a transaction opens.
func TestSetPlaybackPolicy_ApplyToExistingRequiresStream(t *testing.T) {
	for name, req := range map[string]*commodorepb.SetPlaybackPolicyRequest{
		"recording": {DvrRecordingId: policyTestRecordingHash},
		"vod":       {VodAssetId: "vod-1"},
		"clip":      {ClipId: "clip-1"},
	} {
		t.Run(name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			req.Type = "public"
			req.ApplyToExistingMedia = true
			_, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), req)
			wantCode(t, err, codes.InvalidArgument)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet: %v", err)
			}
		})
	}
}

// A webhook policy without a secret reuses the one the recording's playback
// is checked with, and writes it onto the recording.
func TestSetPlaybackPolicy_RecordingReusesWebhookSecret(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.webhookDestinationPolicy = resolvingPolicy("93.184.216.34")
	expectBlockedValue(mock, "target_host", "unrelated.example")

	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)FROM commodore\.dvr_recordings d.*d\.dvr_hash=\$2`).
		WithArgs(testTenantID, policyTestRecordingHash).
		WillReturnRows(dvrRecordingRow(policyTestRecordingID, policyTestRecordingHash, "dvr-internal"))
	mock.ExpectQuery(`(?s)FROM commodore\.clips AS c.*UNION ALL.*FROM commodore\.dvr_recordings AS d`).
		WithArgs(policyTestRecordingID).
		WillReturnRows(sqlmock.NewRows([]string{
			"authority_id", "artifact_kind", "artifact_hash", "tenant_id", "user_id", "stream_id", "internal_name",
			"playback_id", "origin_cluster_id", "requires_auth", "playback_policy", "playback_webhook_secret_enc",
			"parent_stream_exists", "parent_stream_internal_name", "age_seconds", "supersedes_id",
		}).AddRow(policyTestRecordingID, "dvr", policyTestRecordingHash, testTenantID, "u1", policyTestStreamID, "dvr-internal",
			"DVRPlayback", "", true, `{"type":"webhook"}`, "enc-secret", true, "stream-internal", 10, ""))
	mock.ExpectQuery(`(?s)UPDATE commodore\.dvr_recordings AS dvr.*RETURNING dvr\.dvr_hash, dvr\.id`).
		WithArgs(true, sqlmock.AnyArg(), sql.NullString{String: "enc-secret", Valid: true}, policyTestRecordingHash, testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"dvr_hash", "id"}).AddRow(policyTestRecordingHash, policyTestRecordingID))
	mock.ExpectQuery(`(?s)FROM commodore\.dvr_chapter_playback.*WHERE dvr_hash = ANY`).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash"}))
	mock.ExpectQuery(`(?s)FROM commodore\.dvr_recordings d.*d\.dvr_hash=\$2`).
		WithArgs(testTenantID, policyTestRecordingID).
		WillReturnRows(dvrRecordingRow(policyTestRecordingID, policyTestRecordingHash, "dvr-internal"))
	mock.ExpectQuery(`INSERT INTO commodore\.playback_policy_invalidation_outbox`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("outbox-1"))
	mock.ExpectExec(`SELECT commodore\.enqueue_media_authority_obligation`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLegacyEventInsert(mock, eventPlaybackPolicyChanged)
	mock.ExpectCommit()

	_, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), &commodorepb.SetPlaybackPolicyRequest{
		DvrRecordingId: policyTestRecordingHash,
		Type:           "webhook",
		Webhook:        &commodorepb.PlaybackWebhookPolicy{Url: "https://hooks.customer.example/playback"},
	})
	if err != nil {
		t.Fatalf("SetPlaybackPolicy: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// A chapter's policy follows its recording, so a chapter target is refused
// with the recording's dvr_hash to change instead.
func TestSetPlaybackPolicy_ChapterNamesItsRecording(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)UPDATE commodore\.vod_assets AS v.*origin_type.*dvr_chapter`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`(?s)SELECT EXISTS.*origin_type = 'dvr_chapter'`).
		WithArgs("chapter-1", testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(`(?s)SELECT COALESCE\(origin_cluster_id, ''\) AS origin_cluster_id,\s+vod_hash`).
		WithArgs("chapter-1", testTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"origin_cluster_id", "vod_hash", "origin_type"}).AddRow("", "chapterhash1", "dvr_chapter"))
	mock.ExpectQuery(`(?s)SELECT chapter\.artifact_hash,recording\.id::text AS recording_id`).
		WithArgs(testTenantID, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "recording_id"}).AddRow("chapterhash1", policyTestRecordingID))
	mock.ExpectQuery(`(?s)FROM commodore\.dvr_recordings d.*d\.dvr_hash=\$2`).
		WithArgs(testTenantID, policyTestRecordingID).
		WillReturnRows(dvrRecordingRow(policyTestRecordingID, policyTestRecordingHash, "dvr-internal"))
	mock.ExpectRollback()

	_, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), &commodorepb.SetPlaybackPolicyRequest{
		VodAssetId: "chapter-1", Type: "public",
	})
	wantCode(t, err, codes.FailedPrecondition)
	if msg := status.Convert(err).Message(); !strings.Contains(msg, policyTestRecordingHash) {
		t.Fatalf("message = %q, want the recording's dvr_hash %s", msg, policyTestRecordingHash)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// expectStreamPolicyChange expects a stream change's writes with the given
// apply_to_existing value: one recording with one chapter, no chapter without
// a recording, and with the flag two clips.
func expectStreamPolicyChange(mock sqlmock.Sqlmock, applyToExisting bool) {
	mock.ExpectQuery(`(?s)SELECT internal_name\s+FROM commodore\.streams`).
		WillReturnRows(sqlmock.NewRows([]string{"internal_name"}).AddRow("stream-internal"))
	mock.ExpectBegin()
	mock.ExpectQuery(`(?s)UPDATE commodore\.streams.*RETURNING id::text`).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(policyTestStreamID))
	mock.ExpectQuery(`(?s)UPDATE commodore\.dvr_recordings AS dvr.*RETURNING dvr\.dvr_hash$`).
		WithArgs(false, sqlmock.AnyArg(), sqlmock.AnyArg(), policyTestStreamID, testTenantID, applyToExisting).
		WillReturnRows(sqlmock.NewRows([]string{"dvr_hash"}).AddRow(policyTestRecordingHash))
	mock.ExpectQuery(`(?s)FROM commodore\.dvr_chapter_playback.*WHERE dvr_hash = ANY`).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash"}).AddRow("chapter-a"))
	mock.ExpectExec(`(?s)UPDATE commodore\.vod_assets.*origin_type = 'dvr_chapter'`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)WITH mine AS MATERIALIZED.*recording_missing`).
		WillReturnRows(sqlmock.NewRows([]string{"vod_hash", "recording_missing"}))
	if applyToExisting {
		mock.ExpectExec(`(?s)UPDATE commodore\.clips`).
			WillReturnResult(sqlmock.NewResult(0, 2))
	}
	mock.ExpectQuery(`INSERT INTO commodore\.playback_policy_invalidation_outbox`).
		WithArgs(testTenantID, "policy_change", jsonArg{want: []string{"stream-internal"}}).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("outbox-1"))
	mock.ExpectExec(`SELECT commodore\.enqueue_media_authority_obligation`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)WITH recordings AS MATERIALIZED`).
		WillReturnRows(sqlmock.NewRows([]string{"enqueued"}).AddRow(int64(0)))
	expectDualEventInsert(mock, "stream.updated", eventStreamUpdated)
}

// A stream change made with apply_to_existing_media passes the flag to the
// recording write, rewrites the stream's clips, keeps stream_updated, and adds
// one internal audit summary carrying the written row counts.
func TestSetPlaybackPolicy_StreamApplyToExistingRecordsAuditSummary(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()

	expectStreamPolicyChange(mock, true)
	mismatch := expectServiceEventPayload(mock, eventStreamPlaybackPolicyAppliedToExisting, func(event *ipcpb.ServiceEvent) error {
		change := event.GetStreamChangeEvent()
		if event.GetResourceId() != policyTestStreamID || change.GetStreamId() != policyTestStreamID {
			return fmt.Errorf("stream = %q / %q", event.GetResourceId(), change.GetStreamId())
		}
		if change.RecordingsUpdated == nil || change.ChaptersUpdated == nil || change.ClipsUpdated == nil ||
			change.GetRecordingsUpdated() != 1 || change.GetChaptersUpdated() != 1 || change.GetClipsUpdated() != 2 {
			return fmt.Errorf("counts = %v/%v/%v, want 1/1/2", change.RecordingsUpdated, change.ChaptersUpdated, change.ClipsUpdated)
		}
		return nil
	})
	mock.ExpectCommit()

	req := publicPolicyRequest()
	req.StreamId = policyTestStreamID
	req.ApplyToExistingMedia = true
	if _, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), req); err != nil {
		t.Fatalf("SetPlaybackPolicy: %v (payload mismatch: %v)", err, *mismatch)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// Without the flag a stream change leaves clips and ended recordings alone and
// records no audit summary.
func TestSetPlaybackPolicy_StreamWithoutApplyToExistingHasNoAuditSummary(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()

	expectStreamPolicyChange(mock, false)
	mock.ExpectCommit()

	req := publicPolicyRequest()
	req.StreamId = policyTestStreamID
	if _, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), req); err != nil {
		t.Fatalf("SetPlaybackPolicy: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// A zero count is still written, so the stored summary keeps all three.
func TestStreamPolicyAppliedEventKeepsZeroCounts(t *testing.T) {
	s := &CommodoreServer{}
	event := s.buildStreamPolicyAppliedEvent(testTenantID, "u1", policyTestStreamID, playbackPolicyCounts{Recordings: 3})
	payload, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(event.GetStreamChangeEvent())
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{"recordings_updated": 3, "chapters_updated": 0, "clips_updated": 0} {
		if got, ok := decoded[key]; !ok || got != want {
			t.Fatalf("%s = %v (present %v), want %v in %s", key, got, ok, want, payload)
		}
	}
}
