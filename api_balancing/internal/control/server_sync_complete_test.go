package control

import (
	"context"
	"database/sql"
	"errors"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/storage"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestProcessSyncComplete_NilRepo_EarlyReturn(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	artifactRepo = nil // override
	logger := logging.NewLogger()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1",
		Status:    "success",
	}, "node-1", logger)

	// No DB expectations set — should not query
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

const metadataSelectRe = "SELECT COALESCE\\(artifact_type, ''\\)::text AS artifact_type, COALESCE\\(stream_internal_name, ''\\)::text AS stream_internal_name, COALESCE\\(format, ''\\)::text AS format, COALESCE\\(tenant_id::text, ''\\)::text AS tenant_id, COALESCE\\(stream_id::text, ''\\)::text AS stream_id, COALESCE\\(sync_object_key, ''\\)::text AS sync_object_key, COALESCE\\(sync_status, ''\\)::text AS sync_status, COALESCE\\(active_object_key, ''\\)::text AS active_object_key"

// expectMetadata queues the attempt-SCOPED pre-transaction identity read. The read matches the row only
// when the echoed request id ($2) + authenticated node ($3) equal the persisted main/dtsh attempt, so the
// helper takes them explicitly. syncStatus drives the publication branch (in_progress → main upload);
// activeKey is the row's CURRENT active_object_key (empty on a first sync; the previous version on re-sync).
// The three trailing (optional) values are the row's CURRENT active_dtsh_key, s3_url, and dtsh_sync_request_id
// — empty by default (first sync). Tests exercising the incremental-.dtsh supersede, the legacy s3_url
// recovery, or the overlapping-incremental-.dtsh clear pass them.
var syncCompletionAttemptColumns = []string{"artifact_type", "stream_internal_name", "format", "tenant_id", "stream_id", "sync_object_key", "sync_status",
	"active_object_key", "active_dtsh_key", "s3_url", "dtsh_sync_request_id", "dtsh_sync_media_key", "media_key", "vod_key"}

func expectMetadata(mock sqlmock.Sqlmock, hash, requestID, node, artifactType, internalName, format, tenant, streamID, activeKey, syncStatus, objectKey string, extra ...string) {
	activeDtshKey, s3URL, dtshReq := "", "", ""
	if len(extra) > 0 {
		activeDtshKey = extra[0]
	}
	if len(extra) > 1 {
		s3URL = extra[1]
	}
	if len(extra) > 2 {
		dtshReq = extra[2]
	}
	// The media key an outstanding .dtsh attempt was claimed for is the current
	// media's unless a test names another (extra[3]).
	mediaKey := activeKey
	if mediaKey == "" {
		mediaKey = objectKey
	}
	attemptMediaKey := mediaKey
	if len(extra) > 3 {
		attemptMediaKey = extra[3]
	}
	// The pre-read is tenant-scoped ($2 = the identity-resolved owner tenant, "tenant-1" in these tests),
	// then attempt+node scoped ($3/$4).
	mock.ExpectQuery(metadataSelectRe).WithArgs(hash, "tenant-1", requestID, node).
		WillReturnRows(sqlmock.NewRows(syncCompletionAttemptColumns).
			AddRow(artifactType, internalName, format, tenant, streamID, objectKey, syncStatus, activeKey, activeDtshKey, s3URL, dtshReq, attemptMediaKey, mediaKey, ""))
}

// expectLedgerRecord queues the standalone (out-of-tx) publication-ledger INSERT that precedes each promote —
// one statement per attempt-object pair (staging + candidate). The staging key pins it; the rest is loose.
func expectLedgerRecord(mock sqlmock.Sqlmock, stagingKey string) {
	mock.ExpectExec("INSERT INTO foghorn.freeze_publication_ledger").
		WithArgs(stagingKey, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// expectMultipartUpload queues the read of the attempt's recorded upload. HEADs that report size for the
// candidate make the completion find its object already published.
func expectMultipartUpload(mock sqlmock.Sqlmock, size int64) {
	mock.ExpectQuery("FROM foghorn.freeze_publication_ledger").
		WillReturnRows(sqlmock.NewRows([]string{"upload_id", "expected_size_bytes"}).AddRow("upload-1", size))
}

// expectLedgerClear queues the in-tx publication-ledger DELETE a committing completion issues for its own keys.
func expectLedgerClear(mock sqlmock.Sqlmock) {
	mock.ExpectExec("DELETE FROM foghorn.freeze_publication_ledger").WillReturnResult(sqlmock.NewResult(0, 1))
}

// stagingHead returns a headObjectInfoFn that reports the MAIN staging object (…mp4.staging.<attempt>) as
// present at mainSize, and the .dtsh staging object (…mp4.dtsh.staging.<attempt>) per dtshPresent/dtshSize.
func stagingHead(mainSize int64, dtshPresent bool, dtshSize int64) func(context.Context, string) (bool, int64, string, error) {
	return func(_ context.Context, key string) (bool, int64, string, error) {
		if strings.Contains(key, ".dtsh.staging.") {
			return dtshPresent, dtshSize, "etag-dtsh", nil
		}
		return true, mainSize, "etag-main", nil
	}
}

// expectNodeCopyGained queues the AddCachedNodeCopyTx sequence for a freshly-present cache copy,
// including the durable node-copy outbox write.
func expectNodeCopyGained(mock sqlmock.Sqlmock, hash, node string, size ...int64) {
	sz := int64(0)
	if len(size) > 0 {
		sz = size[0]
	}
	expectPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, hash, 0, node)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes").
		WithArgs(hash, node).
		WillReturnRows(sqlmock.NewRows([]string{"role", "is_orphaned", "is_complete"}))
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes").
		WithArgs(hash, node, "", sz, int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"size_bytes"}).AddRow(int64(0)))
	expectNodeCopyTenants(mock, hash, mockTenantUUID)
	expectNodeCopyEmitFor(mock, hash, node, mockTenantUUID, 1, 1)
}

// A successful main-upload completion verifies + PROMOTES the staging object, then applies the guarded
// transaction (UPDATE, node copy, vod_metadata) atomically. The default mock reports staging present at
// verifiedMockObjectSize (1024), so the promoted size is 1024.
func TestProcessSyncComplete_Success_AppliesGuardedTransaction(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 1024)

	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/vods/hash-1/hash-1.mp4")
	// Each attempt-object pair (staging + candidate) is durably recorded in the publication ledger BEFORE it is
	// promoted (main, then bundled .dtsh).
	expectMultipartUpload(mock, 1024)
	expectLedgerRecord(mock, FreezeStagingKey("tenant-1/vods/hash-1/hash-1.mp4.dtsh", "req-1"))
	mock.ExpectBegin()
	// Publication flips active_object_key ($9) and s3_url to the fresh version key (candidate + ".att-" + req),
	// and active_dtsh_key ($10) to the version-addressed .dtsh candidate when the upload bundled it.
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*active_object_key = COALESCE.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/vods/hash-1/hash-1.mp4.att-req-1", "tenant-1/vods/hash-1/hash-1.mp4.att-req-1", true, nil, FreezePublishDtshKey("tenant-1/vods/hash-1/hash-1.mp4", "req-1"), int64(1024), "hash-1", "tenant-1", "req-1", "node-1", "tenant-1/vods/hash-1/hash-1.mp4").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("hash-1", "tenant-1/vods/hash-1/hash-1.mp4.att-req-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	// Both staging objects are durably enqueued for deletion IN the transaction (main then .dtsh).
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey("tenant-1/vods/hash-1/hash-1.mp4.dtsh", "req-1"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success", RequestId: "req-1", DtshIncluded: true,
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// The main object AND the .dtsh index were each published (promoted staging → fresh version key).
	s3Mock.mu.Lock()
	defer s3Mock.mu.Unlock()
	if len(s3Mock.promoteCalls) != 1 {
		t.Fatalf("expected 1 copy (the .dtsh index, never the media), got %d", len(s3Mock.promoteCalls))
	}
}

// A main upload that BUNDLES a .dtsh while an OVERLAPPING incremental .dtsh attempt (a different request id)
// is in-flight: the guarded UPDATE clears that overlapping identity, so the completion must enqueue the
// overlapping attempt's .dtsh staging AND its versioned candidate — otherwise those objects leak once the
// identity is gone. Its own bundled .dtsh (req-1) keys are enqueued/kept separately.
func TestProcessSyncComplete_BundledDtshEnqueuesOverlappingIncrementalAttempt(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 1024)

	obj := "tenant-1/vods/hash-1/hash-1.mp4"
	// extra: active_dtsh_key="", s3_url="", dtsh_sync_request_id="old-dtsh" (the overlapping in-flight attempt).
	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", obj, "", "", "old-dtsh")
	expectMultipartUpload(mock, 1024)
	expectLedgerRecord(mock, FreezeStagingKey(obj+".dtsh", "req-1"))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*active_object_key = COALESCE.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/"+obj+".att-req-1", obj+".att-req-1", true, nil, FreezePublishDtshKey(obj, "req-1"), int64(1024), "hash-1", "tenant-1", "req-1", "node-1", obj).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// The overlapping incremental .dtsh attempt's staging + candidate are enqueued (before the node copy).
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey(obj+".dtsh", "old-dtsh"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezePublishDtshKey(obj, "old-dtsh"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("hash-1", obj+".att-req-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	// This attempt's OWN main + bundled .dtsh staging objects (req-1) are enqueued last.
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey(obj+".dtsh", "req-1"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success", RequestId: "req-1", DtshIncluded: true,
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A staged object with size 0 is REFUSED for clip/VOD (a durable media object is never empty): no
// transaction opens, no promotion, the attempt stays in_progress.
func TestProcessSyncComplete_ZeroSizeRefused(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = func(context.Context, string) (bool, int64, string, error) { return true, 0, "e", nil }

	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/s-int/clips/hash-1.mp4")
	// No ExpectBegin: a 0-byte staged object fails closed.
	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(s3Mock.promoteCalls) != 0 {
		t.Fatal("must not promote a 0-byte object")
	}
}

// dtsh_included but the .dtsh index absent → the main object still promotes but dtsh is NOT finalized
// ($2 = dtsh_synced = false).
func TestProcessSyncComplete_DtshAbsentNotFinalized(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(2048, false, 0) // main present @2048; .dtsh absent

	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/vods/hash-1/hash-1.mp4")
	// Only the MAIN pair is recorded — the .dtsh is absent so it is never promoted (nor ledger-recorded).
	expectMultipartUpload(mock, 2048)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/vods/hash-1/hash-1.mp4.att-req-1", "tenant-1/vods/hash-1/hash-1.mp4.att-req-1", false, nil, "", int64(2048), "hash-1", "tenant-1", "req-1", "node-1", "tenant-1/vods/hash-1/hash-1.mp4").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "node-1", 2048)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("hash-1", "tenant-1/vods/hash-1/hash-1.mp4.att-req-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	// Only the MAIN staging object is enqueued (the .dtsh was absent, so it was never promoted).
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success", RequestId: "req-1", DtshIncluded: true,
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A bundled .dtsh whose PROMOTE fails (or is invalid/zero-byte, or whose ledger write fails) downgrades
// dtsh_synced but must NOT leak the already-uploaded .dtsh staging object: because the staging was HEAD-verified
// present, it is scheduled for cleanup and the committing main completion enqueues it alongside the main staging.
func TestProcessSyncComplete_DtshPromoteFailsStillCleansDtshStaging(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 1024) // main + .dtsh staging both present
	obj := "tenant-1/vods/hash-1/hash-1.mp4"
	// Main promote succeeds; the .dtsh promote fails.
	s3Mock.promoteObjectFn = func(_ context.Context, _, dst, _ string) error {
		if strings.Contains(dst, ".dtsh.att-") {
			return errors.New("precondition failed")
		}
		return nil
	}

	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", obj)
	// Both pairs recorded before their promotes (the .dtsh candidate's promote then fails).
	expectMultipartUpload(mock, 1024)
	expectLedgerRecord(mock, FreezeStagingKey(obj+".dtsh", "req-1"))
	mock.ExpectBegin()
	// dtsh_synced ($2) is FALSE (downgraded); $10 (publishDtshKey) empty.
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/"+obj+".att-req-1", obj+".att-req-1", false, nil, "", int64(1024), "hash-1", "tenant-1", "req-1", "node-1", obj).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("hash-1", obj+".att-req-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	// BOTH staging objects are enqueued — the main and the .dtsh (present-but-not-finalized) — so neither leaks.
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey(obj+".dtsh", "req-1"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success", RequestId: "req-1", DtshIncluded: true,
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A staged object that is ABSENT is REFUSED before any durable promotion: the node reported success
// without a verified upload. No transaction, no promotion.
func TestProcessSyncComplete_UnverifiedObjectRefused(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = func(context.Context, string) (bool, int64, string, error) { return false, 0, "", nil }

	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/s-int/clips/hash-1.mp4")
	mock.ExpectQuery("FROM foghorn.freeze_publication_ledger").
		WillReturnRows(sqlmock.NewRows([]string{"upload_id", "expected_size_bytes"}).AddRow("", 0))
	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(s3Mock.promoteCalls) != 0 {
		t.Fatal("must not promote an absent object")
	}
}

// A transient HEAD failure is RETRYABLE (no transaction, left in_progress).
func TestProcessSyncComplete_VerificationHeadErrorRetryable(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = func(context.Context, string) (bool, int64, string, error) {
		return false, 0, "", errors.New("head timeout")
	}

	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/s-int/clips/hash-1.mp4")
	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A failed publication copy (staging overwritten mid-flight / transient) is RETRYABLE — never a false
// success. Publication runs OUTSIDE the transaction to a fresh candidate key; on failure the attempt stays
// in_progress and the (possibly-partial) candidate is durably enqueued for cleanup. No transaction opens.
func TestProcessSyncComplete_PublicationFailureRetryable(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = func(context.Context, string) (bool, int64, string, error) { return false, 0, "", nil }
	s3Mock.listPartsFn = func(string, string) ([]storage.UploadedPart, error) {
		return []storage.UploadedPart{{PartNumber: 1, ETag: "etag", SizeBytes: 1024}}, nil
	}
	completions := 0
	s3Mock.completeMultipartFn = func(string, string, []storage.CompletedPart) error {
		completions++
		return errors.New("store unavailable")
	}

	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/s-int/clips/hash-1.mp4")
	// The completion FAILS and the object is absent, so no transaction opens. The ledger row survives: the sweep
	// leaves it while this attempt is still retrying, so a retry finishes the same upload.
	expectMultipartUpload(mock, 1024)

	if err := processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logger); err == nil {
		t.Error("transient publication failure was acknowledged; the durable completion must be retried")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if completions != 1 || len(s3Mock.promoteCalls) != 0 {
		t.Fatalf("completions = %d, copies = %v; want one completion and no copy", completions, s3Mock.promoteCalls)
	}
}

// A completion whose pre-read matched and whose staging verified, but whose guarded CAS then affects ZERO
// rows (retired / a concurrent completion won mid-flight), publishes to a FRESH candidate key that is never
// referenced (the pointer flip is rejected). The losing attempt enqueues that orphan candidate for cleanup
// and never overwrites the winner's object.
func TestProcessSyncComplete_LostCAS_OrphanCandidateCleanedUp(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0) // main staging verifies; no dtsh

	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/s-int/clips/hash-1.mp4")
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	// The guarded CAS affects ZERO rows: this attempt lost the race, so the pointer is NOT flipped. Nothing is
	// cleaned inline — the orphaned candidate stays in the ledger for reconcileFreezePublicationLedger to collect
	// durably (req-aware). The transaction simply rolls back.
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/s-int/clips/hash-1.mp4.att-req-1", "tenant-1/s-int/clips/hash-1.mp4.att-req-1", false, nil, "", int64(1024), "hash-1", "tenant-1", "req-1", "node-1", "tenant-1/s-int/clips/hash-1.mp4").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(s3Mock.promoteCalls) != 0 {
		t.Fatalf("expected the media to be published without a copy, got %d", len(s3Mock.promoteCalls))
	}
}

// CRITICAL: a concurrent DUPLICATE of the SAME attempt publishes the SAME candidate; if that duplicate won
// the CAS, this candidate is the LIVE active_object_key. The lost-CAS path must NOT enqueue it for deletion.
func TestProcessSyncComplete_LostCAS_DuplicateSuccess_DoesNotDeleteLiveObject(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0)

	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/s-int/clips/hash-1.mp4")
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/s-int/clips/hash-1.mp4.att-req-1", "tenant-1/s-int/clips/hash-1.mp4.att-req-1", false, nil, "", int64(1024), "hash-1", "tenant-1", "req-1", "node-1", "tenant-1/s-int/clips/hash-1.mp4").
		WillReturnResult(sqlmock.NewResult(0, 0))
	// A concurrent duplicate of THIS attempt already committed the SAME candidate as active. The lost-CAS path
	// does nothing inline; the ledger sweep re-reads active pointers and, finding the candidate LIVE, drops the
	// ledger row WITHOUT deleting the object. Roll back.
	mock.ExpectRollback()

	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// MIXED DUPLICATE: two completions for the same main attempt DISAGREE on dtsh_included. The dtsh_included=false
// completion wins the main CAS (clearing active_dtsh_key), while THIS dtsh_included=true completion has already
// published its .dtsh candidate and then loses the main CAS. The main candidate is LIVE (both published the same
// deterministic key) so it must NOT be deleted — but the .dtsh candidate is orphaned (the winner cleared the
// pointer) and MUST be enqueued. The two candidates are reconciled INDEPENDENTLY.
func TestProcessSyncComplete_LostCAS_MixedDuplicateEnqueuesOrphanedDtshOnly(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 1024) // main + dtsh both staged & promoted

	obj := "tenant-1/s-int/clips/hash-1.mp4"
	expectMetadata(mock, "hash-1", "req-1", "node-1", "clip", "s-int", "mp4", "tenant-1", "", "", "in_progress", obj)
	// BOTH pairs (main + .dtsh) are recorded in the ledger before their promotes.
	expectMultipartUpload(mock, 1024)
	expectLedgerRecord(mock, FreezeStagingKey(obj+".dtsh", "req-1"))
	mock.ExpectBegin()
	// This attempt LOSES the main CAS (0 rows) after publishing BOTH candidates.
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/"+obj+".att-req-1", obj+".att-req-1", true, nil, FreezePublishDtshKey(obj, "req-1"), int64(1024), "hash-1", "tenant-1", "req-1", "node-1", obj).
		WillReturnResult(sqlmock.NewResult(0, 0))
	// dtsh_included=true → the dtsh-only branch runs its CAS, which also matches 0 rows. Nothing is cleaned
	// inline; the orphaned .dtsh candidate stays in the ledger, and the req-aware sweep — finding the main
	// candidate LIVE but active_dtsh_key EMPTY (the dtsh_included=false winner cleared it) — collects ONLY the
	// orphaned .dtsh candidate. Roll back.
	mock.ExpectExec("UPDATE foghorn.artifacts.*dtsh_synced = true, dtsh_version = \\$1.*\\$1::bigint > COALESCE\\(dtsh_version, -1\\).*dtsh_sync_request_id = \\$4 AND dtsh_sync_node_id = \\$5.*tenant_id::text = \\$6").
		WithArgs(nil, FreezePublishDtshKey(obj, "req-1"), "hash-1", "req-1", "node-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1", DtshIncluded: true}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(s3Mock.promoteCalls) != 1 {
		t.Fatalf("expected 1 copy (the .dtsh index, never the media), got %d", len(s3Mock.promoteCalls))
	}
}

// Durable state records the PROVIDER-OBSERVED (staging) size, never the node's assertion: $4 = 4242
// (staging size), not the node-reported SizeBytes (100).
func TestProcessSyncComplete_UsesProviderObservedSize(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(4242, true, 10)

	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/vods/hash-1/hash-1.mp4")
	expectMultipartUpload(mock, 4242)
	expectLedgerRecord(mock, FreezeStagingKey("tenant-1/vods/hash-1/hash-1.mp4.dtsh", "req-1"))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/vods/hash-1/hash-1.mp4.att-req-1", "tenant-1/vods/hash-1/hash-1.mp4.att-req-1", true, nil, FreezePublishDtshKey("tenant-1/vods/hash-1/hash-1.mp4", "req-1"), int64(4242), "hash-1", "tenant-1", "req-1", "node-1", "tenant-1/vods/hash-1/hash-1.mp4").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "node-1", 4242)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("hash-1", "tenant-1/vods/hash-1/hash-1.mp4.att-req-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey("tenant-1/vods/hash-1/hash-1.mp4.dtsh", "req-1"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success", SizeBytes: 100, RequestId: "req-1", DtshIncluded: true,
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Completion promotes the EXACT persisted canonical key (the staging→canonical copy targets it), and
// vod_metadata.s3_key is that key verbatim — never a format-reconstructed key.
func TestProcessSyncComplete_ConsumesPersistedObjectKey(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 1024)

	expectMetadata(mock, "hash-k", "req-k", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/frozen/hash-k.custom")
	expectMultipartUpload(mock, 1024)
	expectLedgerRecord(mock, FreezeStagingKey("tenant-1/frozen/hash-k.custom.dtsh", "req-k"))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/frozen/hash-k.custom.att-req-k", "tenant-1/frozen/hash-k.custom.att-req-k", true, nil, FreezePublishDtshKey("tenant-1/frozen/hash-k.custom", "req-k"), int64(1024), "hash-k", "tenant-1", "req-k", "node-1", "tenant-1/frozen/hash-k.custom").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-k", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("hash-k", "tenant-1/frozen/hash-k.custom.att-req-k", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey("tenant-1/frozen/hash-k.custom.dtsh", "req-k"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-k", Status: "success", RequestId: "req-k", DtshIncluded: true,
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An incremental .dtsh sync runs on an ALREADY-SYNCED artifact (sync_status='synced' at pre-read): no
// staging promotion runs, the main-upload guard matches nothing, and the dtsh transition applies against
// the persisted DTSH attempt.
func TestProcessSyncComplete_DtshOnlyOnSyncedArtifact(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 512) // .dtsh present & non-empty

	// The row is ALREADY synced at active_object_key = <version>; the incremental .dtsh co-locates under it.
	expectMetadata(mock, "hash-d", "req-d", "node-1", "clip", "clip-int", "mp4", "tenant-1", "", "tenant-1/clip-int/clips/hash-d.mp4.att-orig", "synced", "tenant-1/clip-int/clips/hash-d.mp4")
	// No main object promotes on a synced row; only the incremental .dtsh pair is recorded before its promote.
	expectLedgerRecord(mock, FreezeStagingKey("tenant-1/clip-int/clips/hash-d.mp4.dtsh", "req-d"))
	mock.ExpectBegin()
	// Main-upload guard matches nothing; $4 (size)=0 (no main publish on a synced row); $9 (publishMainKey)="";
	// $10 (publishDtshKey) = the version-addressed .dtsh candidate this incremental attempt published.
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/clip-int/clips/hash-d.mp4.att-orig", "", true, int64(9), FreezePublishDtshKey("tenant-1/clip-int/clips/hash-d.mp4", "req-d"), int64(0), "hash-d", "tenant-1", "req-d", "node-1", "tenant-1/clip-int/clips/hash-d.mp4").
		WillReturnResult(sqlmock.NewResult(0, 0))
	// The dtsh-only UPDATE flips active_dtsh_key ($2) to the freshly-published versioned index.
	mock.ExpectExec("UPDATE foghorn.artifacts.*dtsh_synced = true, dtsh_version = \\$1.*\\$1::bigint > COALESCE\\(dtsh_version, -1\\).*dtsh_sync_request_id = \\$4 AND dtsh_sync_node_id = \\$5.*tenant_id::text = \\$6").
		WithArgs(int64(9), FreezePublishDtshKey("tenant-1/clip-int/clips/hash-d.mp4", "req-d"), "hash-d", "req-d", "node-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	// The promoted .dtsh staging object is durably enqueued for deletion IN the dtsh-only transaction.
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey("tenant-1/clip-int/clips/hash-d.mp4.dtsh", "req-d"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-d", Status: "success", RequestId: "req-d", DtshIncluded: true, IndexVersion: new(int64(9)),
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A completion whose echoed attempt id matches NO persisted attempt for this node reads no row: tenant/
// descriptor stay empty and the completion is refused before any transaction (server-derived URL empty).
func TestProcessSyncComplete_UnmatchedAttempt_NoOp(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	// Attempt-scoped pre-read returns NO row (the echoed id/node match no persisted attempt).
	mock.ExpectQuery(metadataSelectRe).
		WithArgs("hash-1", "tenant-1", "stale-req", "node-1").
		WillReturnError(errors.New("sql: no rows in result set"))
	// No ExpectBegin — refused before any transaction.
	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success", RequestId: "stale-req",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A clip/vod completion whose row carries NO persisted sync_object_key must be REFUSED before any
// transaction (the claim binds the descriptor; completion never promotes an unverified key).
func TestProcessSyncComplete_DescriptorlessClipRefused(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	expectMetadata(mock, "clip-hash", "req-c", "node-1", "clip", "stream-1", "mp4", "tenant-1", "", "", "in_progress", "")
	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "clip-hash", Status: "success", RequestId: "req-c",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The attempt-scoped identity pre-read fails CLOSED on a genuine query error: rejected BEFORE any
// transaction opens — no promotion, no node copy, no outbox.
func TestProcessSyncComplete_IdentityReadError_FailsClosed(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	mock.ExpectQuery(metadataSelectRe).
		WithArgs("hash-e", "tenant-1", "req-e", "node-1").
		WillReturnError(errors.New("db down"))
	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-e", Status: "success", RequestId: "req-e",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Failure path: a DB error while locking the outstanding attempt rejects the failure completion (fail
// closed) — no orphaning, transaction rolled back. The failed path does not use the attempt-scoped read.
func TestProcessSyncComplete_Failed_GuardDBError_FailsClosed(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("connection reset", "hash-fail", "req-x", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(tenant_id::text, ''\)::text AS tenant_id, COALESCE\(sync_object_key, ''\)::text AS sync_object_key FROM foghorn.artifacts.*sync_status = 'in_progress'`).
		WithArgs("hash-fail", "req-x", "node-1", "tenant-1").
		WillReturnError(errors.New("db down"))
	mock.ExpectRollback()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-fail", Status: "failed", Error: "connection reset", RequestId: "req-x",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Completion attributes the node-copy to the AUTHENTICATED CONNECTION identity ($6 / cache-upsert node arg
// = "fallback-node").
func TestProcessSyncComplete_PayloadNodeIDIgnored_UsesConnectionIdentity(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0)

	expectMetadata(mock, "hash-1", "", "fallback-node", "clip", "clip-int", "mp4", "tenant-1", "", "", "in_progress", "tenant-1/clip-int/clips/hash-1.mp4")
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'in_progress'").
		WithArgs(sqlmock.AnyArg(), "tenant-1/clip-int/clips/hash-1.mp4.att-", false, nil, "", int64(1024), "hash-1", "tenant-1", "", "fallback-node", "tenant-1/clip-int/clips/hash-1.mp4").
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "fallback-node", 1024)
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-1", Status: "success",
	}, "fallback-node", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Re-publishing a VOD over a PREVIOUS version durably enqueues the superseded object (and its co-located
// .dtsh) for cleanup IN the transaction — no best-effort post-commit DeleteByURL.
func TestProcessSyncComplete_RepublishEnqueuesSupersededObject(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0)

	// The row is already published at a PREVIOUS version key (active_object_key), which this re-publish
	// supersedes; its .dtsh index is version-addressed at the PREVIOUS active_dtsh_key.
	prev := "tenant-1/vods/vod-hash/vod-hash.mp4.att-prev"
	prevDtsh := "tenant-1/vods/vod-hash/vod-hash.mp4.dtsh.att-prev"
	expectMetadata(mock, "vod-hash", "", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", prev, "in_progress", "tenant-1/vods/vod-hash/vod-hash.mp4", prevDtsh)
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/vods/vod-hash/vod-hash.mp4.att-", "tenant-1/vods/vod-hash/vod-hash.mp4.att-", false, nil, "", int64(1024), "vod-hash", "tenant-1", "", "node-1", "tenant-1/vods/vod-hash/vod-hash.mp4").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("GetKeptVodOriginalKey").WithArgs("vod-hash", "tenant-1").WillReturnRows(sqlmock.NewRows([]string{"original_s3_key"}).AddRow(""))
	// Superseded MEDIA object + its version-addressed .dtsh index enqueued (before node-copy).
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(prev, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(prevDtsh, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "vod-hash", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("vod-hash", "tenant-1/vods/vod-hash/vod-hash.mp4.att-", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "vod-hash", Status: "success",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A LEGACY row (synced before version-addressing, so active_object_key is empty) that is RE-UPLOADED must not
// leak its old durable object: the re-upload resets the row to in_progress, and the completion recovers the
// prior object key prefix-aware from s3_url so the superseded media object AND its co-located .dtsh are durably
// enqueued — even though active_object_key/active_dtsh_key were never populated for this row.
func TestProcessSyncComplete_LegacyRepublishRecoversSupersededObjectFromS3URL(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0) // main staging verifies; no dtsh bundled

	// Legacy synced object lives at the key encoded in s3_url; active_object_key/active_dtsh_key are empty.
	legacyKey := "tenant-1/vods/legacy-hash/legacy.mp4"
	legacyURL := "s3://bucket/" + legacyKey
	// extra params: active_dtsh_key="" (legacy), s3_url=legacyURL.
	expectMetadata(mock, "legacy-hash", "", "node-1", "vod", "vod-int", "mp4", "tenant-1", "", "", "in_progress", legacyKey, "", legacyURL)
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/"+legacyKey+".att-", legacyKey+".att-", false, nil, "", int64(1024), "legacy-hash", "tenant-1", "", "node-1", legacyKey).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("GetKeptVodOriginalKey").WithArgs("legacy-hash", "tenant-1").WillReturnRows(sqlmock.NewRows([]string{"original_s3_key"}).AddRow(""))
	// The prior object recovered from s3_url (== legacyKey) and its co-located .dtsh are enqueued as superseded.
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(legacyKey, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(legacyKey+".dtsh", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "legacy-hash", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("legacy-hash", legacyKey+".att-", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "legacy-hash", Status: "success",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_LegacyRepublishRecoversSupersededObjectFromMetadata(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0)
	previousKey := "vod/tenant-1/legacy-metadata/legacy.mkv.att-original"
	newCanonical := "vod/tenant-1/legacy-metadata/legacy.mp4"
	mock.ExpectQuery(metadataSelectRe).WithArgs("legacy-metadata", "tenant-1", "", "node-1").
		WillReturnRows(sqlmock.NewRows(syncCompletionAttemptColumns).
			AddRow("vod", "vod-int", "mp4", "tenant-1", "", newCanonical, "in_progress", "", "", "", "", "", newCanonical, previousKey))
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/"+newCanonical+".att-", newCanonical+".att-", false, nil, "", int64(1024), "legacy-metadata", "tenant-1", "", "node-1", newCanonical).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("GetKeptVodOriginalKey").WithArgs("legacy-metadata", "tenant-1").WillReturnRows(sqlmock.NewRows([]string{"original_s3_key"}).AddRow(""))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(previousKey, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(previousKey+".dtsh", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "legacy-metadata", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").WithArgs("legacy-metadata", newCanonical+".att-", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()
	processSyncComplete(&ipcpb.SyncComplete{AssetHash: "legacy-metadata", Status: "success"}, "node-1", logging.NewLogger())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_Failed(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	// applyDtshCompletionFailure runs first (tx); no dtsh attempt matches → rollback.
	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("connection reset", "hash-fail", "req-9", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()
	// applySyncCompletionFailure: the guard now RETURNS the descriptor so the ambiguous staging object is
	// durably enqueued for cleanup alongside the failure transition.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(tenant_id::text, ''\)::text AS tenant_id, COALESCE\(sync_object_key, ''\)::text AS sync_object_key FROM foghorn.artifacts.*sync_status = 'in_progress'`).
		WithArgs("hash-fail", "req-9", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "sync_object_key"}).AddRow("tenant-1", "obj/hash-fail"))
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = \\$1::text.*tenant_id::text = \\$4").
		WithArgs("failed", "connection reset", "hash-fail", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	// The abandoned attempt's staging + published-candidate objects (main + .dtsh) are ALL durably enqueued —
	// any of them may have landed before the failure, and once the identity is cleared purge cannot derive them.
	for _, k := range []string{
		FreezeStagingKey("obj/hash-fail", "req-9"),
		FreezeStagingKey("obj/hash-fail.dtsh", "req-9"),
		FreezePublishKey("obj/hash-fail", "req-9"),
		FreezePublishDtshKey("obj/hash-fail", "req-9"),
	} {
		mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
			WithArgs(k, sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-fail", Status: "failed", Error: "connection reset", RequestId: "req-9",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_Failed_MismatchIsNoOp(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("connection reset", "hash-fail", "stale-req", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(tenant_id::text, ''\)::text AS tenant_id, COALESCE\(sync_object_key, ''\)::text AS sync_object_key FROM foghorn.artifacts.*status NOT IN \('deleted', 'expired', 'aborted'\).*sync_status = 'in_progress'`).
		WithArgs("hash-fail", "stale-req", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "sync_object_key"}))
	mock.ExpectRollback()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-fail", Status: "failed", Error: "connection reset", RequestId: "stale-req",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_LocalMissing_OtherCopySurvives(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("gone here", "hash-lm", "req-lm", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(tenant_id::text, ''\)::text AS tenant_id, COALESCE\(sync_object_key, ''\)::text AS sync_object_key FROM foghorn.artifacts.*sync_status = 'in_progress'`).
		WithArgs("hash-lm", "req-lm", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "sync_object_key"}).AddRow("tenant-1", "obj/hash-lm"))
	expectPlacementParentLock(mock)
	mock.ExpectQuery("WITH deletion_watermark AS .*DELETE FROM foghorn.artifact_nodes").
		WithArgs("hash-lm", "node-1", int64(1234)).
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow("cache"))
	expectNodeCopyTenants(mock, "hash-lm", mockTenantUUID)
	expectNodeCopyEmitFor(mock, "hash-lm", "node-1", mockTenantUUID, 7, 0)
	mock.ExpectQuery("SELECT count\\(\\*\\) FROM foghorn.artifact_nodes").
		WithArgs("hash-lm", "node-1").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = \\$1::text.*tenant_id::text = \\$4").
		WithArgs("failed", "gone here", "hash-lm", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	for _, k := range []string{
		FreezeStagingKey("obj/hash-lm", "req-lm"),
		FreezeStagingKey("obj/hash-lm.dtsh", "req-lm"),
		FreezePublishKey("obj/hash-lm", "req-lm"),
		FreezePublishDtshKey("obj/hash-lm", "req-lm"),
	} {
		mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
			WithArgs(k, sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectCommit()

	processSyncCompleteAt(&ipcpb.SyncComplete{
		AssetHash: "hash-lm", Status: "failed", Error: "gone here", RequestId: "req-lm", LocalMissing: true,
	}, "node-1", 1234, logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_LocalMissingFencedByNewerInventoryStaysRetryable(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("stale local view", "hash-fenced", "req-fenced", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(tenant_id::text, ''\)::text AS tenant_id, COALESCE\(sync_object_key, ''\)::text AS sync_object_key FROM foghorn.artifacts.*sync_status = 'in_progress'`).
		WithArgs("hash-fenced", "req-fenced", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "sync_object_key"}).AddRow("tenant-1", "obj/hash-fenced"))
	expectPlacementParentLock(mock)
	mock.ExpectQuery("WITH deletion_watermark AS .*DELETE FROM foghorn.artifact_nodes").
		WithArgs("hash-fenced", "node-1", int64(1234)).
		WillReturnRows(sqlmock.NewRows([]string{"role"}))
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-fenced", "node-1").
		WillReturnRows(sqlmock.NewRows([]string{"role", "is_orphaned", "is_complete"}).AddRow("cache", false, true))
	// The newer inventory proves the reporting node still has the copy. Do not
	// exclude that node from a surviving-copy count and then declare terminal loss.
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = \\$1::text.*tenant_id::text = \\$4").
		WithArgs("failed", "stale local view", "hash-fenced", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	for _, key := range []string{
		FreezeStagingKey("obj/hash-fenced", "req-fenced"),
		FreezeStagingKey("obj/hash-fenced.dtsh", "req-fenced"),
		FreezePublishKey("obj/hash-fenced", "req-fenced"),
		FreezePublishDtshKey("obj/hash-fenced", "req-fenced"),
	} {
		mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
			WithArgs(key, sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectCommit()

	processSyncCompleteAt(&ipcpb.SyncComplete{
		AssetHash: "hash-fenced", Status: "failed", Error: "stale local view", RequestId: "req-fenced", LocalMissing: true,
	}, "node-1", 1234, logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_LocalMissingAbsentCopyRemainsRetryable(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("gone", "hash-absent", "req-absent", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(tenant_id::text, ''\)::text AS tenant_id, COALESCE\(sync_object_key, ''\)::text AS sync_object_key FROM foghorn.artifacts.*sync_status = 'in_progress'`).
		WithArgs("hash-absent", "req-absent", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "sync_object_key"}).AddRow("tenant-1", "obj/hash-absent"))
	expectPlacementParentLock(mock)
	mock.ExpectQuery("WITH deletion_watermark AS .*DELETE FROM foghorn.artifact_nodes").
		WithArgs("hash-absent", "node-1", int64(1234)).
		WillReturnRows(sqlmock.NewRows([]string{"role"}))
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-absent", "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = \\$1::text.*tenant_id::text = \\$4").
		WithArgs("failed", "gone", "hash-absent", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	for _, key := range []string{
		FreezeStagingKey("obj/hash-absent", "req-absent"),
		FreezeStagingKey("obj/hash-absent.dtsh", "req-absent"),
		FreezePublishKey("obj/hash-absent", "req-absent"),
		FreezePublishDtshKey("obj/hash-absent", "req-absent"),
	} {
		mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
			WithArgs(key, sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectCommit()

	processSyncCompleteAt(&ipcpb.SyncComplete{
		AssetHash: "hash-absent", Status: "failed", Error: "gone", RequestId: "req-absent", LocalMissing: true,
	}, "node-1", 1234, logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_KeepsOriginalMKVAfterPublishingProcessedVideo(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	logger := logging.NewLogger()
	s3Mock.headObjectInfoFn = stagingHead(1024, false, 0)

	// The row is already published at a PREVIOUS version key (active_object_key), which this re-publish
	// supersedes; its .dtsh index is version-addressed at the PREVIOUS active_dtsh_key.
	prev := "tenant-1/vods/vod-hash/vod-hash.mkv"
	prevDtsh := "tenant-1/vods/vod-hash/vod-hash.mkv.dtsh"
	expectMetadata(mock, "vod-hash", "", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", prev, "in_progress", "tenant-1/vods/vod-hash/vod-hash.mkv", prevDtsh)
	expectMultipartUpload(mock, 1024)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'in_progress'").
		WithArgs("s3://bucket/tenant-1/vods/vod-hash/vod-hash.mkv.att-", "tenant-1/vods/vod-hash/vod-hash.mkv.att-", false, nil, "", int64(1024), "vod-hash", "tenant-1", "", "node-1", "tenant-1/vods/vod-hash/vod-hash.mkv").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("GetKeptVodOriginalKey").WithArgs("vod-hash", "tenant-1").WillReturnRows(sqlmock.NewRows([]string{"original_s3_key"}).AddRow(prev))
	// The original stays referenced; only the superseded index is garbage.
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(prevDtsh, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "vod-hash", "node-1", 1024)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").
		WithArgs("vod-hash", "tenant-1/vods/vod-hash/vod-hash.mkv.att-", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "vod-hash", Status: "success",
	}, "node-1", logger)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_LargePublicationKeepsCompletion(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	const size = int64(3068515312)
	checked := false
	s3Mock.headObjectInfoFn = func(ctx context.Context, _ string) (bool, int64, string, error) {
		checked = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 2*time.Minute {
			t.Errorf("large publication budget=%v; joining a multi-GiB object must exceed the failed 60-second budget", time.Until(deadline))
		}
		return false, 0, "", context.DeadlineExceeded
	}
	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", "", "in_progress", "tenant-1/vods/hash-1/hash-1.mkv")
	expectMultipartUpload(mock, size)
	if err := processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logging.NewLogger()); err == nil {
		t.Error("publication timeout acknowledged instead of retaining the completion")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("the completion never reached the store, so its budget was not checked")
	}
}

func TestProcessSyncComplete_DtshVerificationRetainsCompletion(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	s3Mock.headObjectInfoFn = func(context.Context, string) (bool, int64, string, error) {
		return false, 0, "", context.DeadlineExceeded
	}
	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", "tenant-1/vods/hash-1/hash-1.mkv.version.old", "synced", "tenant-1/vods/hash-1/hash-1.mkv")
	if err := processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1", DtshIncluded: true}, "node-1", logging.NewLogger()); err == nil {
		t.Error("transient index verification was acknowledged instead of retained")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSyncComplete_IdentityUnavailableRetainsCompletion(t *testing.T) {
	_, s3Mock, _ := setupArtifactTestDeps(t)
	identity.SetDefault(identity.NewResolver(identity.Config{RegistryArtifact: func(context.Context, string) (identity.ArtifactIdentity, error) {
		return identity.ArtifactIdentity{}, identity.ErrUnavailable
	}}))
	if err := processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-owner", Status: "success", RequestId: "req-owner"}, "node-1", logging.NewLogger()); err == nil || !strings.Contains(err.Error(), "resolve sync completion owner") {
		t.Fatal("temporary owner lookup failure acknowledged the durable completion")
	}
	if len(s3Mock.promoteCalls) != 0 {
		t.Fatal("unattributed completion published bytes")
	}
}

func TestProcessSyncComplete_StorageUnavailableRetainsCompletion(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	s3Client = nil
	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", "", "in_progress", "tenant-1/vods/hash-1/hash-1.mkv")
	if err := processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logging.NewLogger()); err == nil {
		t.Fatal("unavailable object storage acknowledged the durable completion")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
