package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"mime"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/jobs"
	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const assetRestoreLifetime = 6 * time.Hour

func (s *FoghornGRPCServer) BeginAssetRestore(ctx context.Context, req *foghornpb.BeginAssetRestoreRequest) (*foghornpb.BeginAssetRestoreResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	hash := req.GetArtifactHash()
	digest, digestErr := hex.DecodeString(req.GetSha256())
	partSize, partCount, validSize := storage.PlanServerMultipart(req.GetSizeBytes())
	if err != nil || len(hash) > 32 || !assetKeyComponent(hash) || digestErr != nil || len(digest) != sha256.Size || !validSize {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant, asset hash, digest or source size")
	}
	if s.db == nil || s.s3Client == nil || s.localBackendID() == "" {
		return nil, status.Error(codes.Unavailable, "media storage unavailable")
	}
	request := foghorndb.GetOperatorAssetRestoreForSourceParams{TenantID: tenant.String(), ArtifactHash: hash, Sha256: hex.EncodeToString(digest)}
	q := foghorndb.New(s.db)
	attempt, err := q.GetOperatorAssetRestoreForSource(ctx, request)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, s.operatorRestoreError("find attempt", err)
	}
	if err == nil && (attempt.CommittedAt.Valid || time.Now().Before(attempt.ExpiresAt)) {
		if attempt.SourceSizeBytes != req.GetSizeBytes() || attempt.BackendID != s.localBackendID() {
			return nil, status.Error(codes.FailedPrecondition, "restore attempt belongs to different storage or source bytes")
		}
		return s.resumeOperatorRestore(ctx, attempt, partSize, partCount)
	}
	asset, err := q.GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenant.String(), ArtifactHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "asset was not found on this cell")
	}
	if err != nil {
		return nil, s.operatorRestoreError("read asset", err)
	}
	if err = validateOperatorRestoreAsset(asset, tenant.String(), s.localBackendID(), req.GetSizeBytes(), req.GetContainer(), req.GetRepair()); err != nil {
		return nil, err
	}
	target, err := q.GetOperatorRepairTarget(ctx, foghorndb.GetOperatorRepairTargetParams{TenantID: tenant.String(), ArtifactHash: hash})
	if err != nil {
		return nil, s.operatorRestoreError("read edge copies", err)
	}
	if err = operatorRestoreTargetError(asset, target, req.GetSizeBytes(), req.GetRepair()); err != nil {
		return nil, err
	}
	reservation := foghorndb.ReserveOperatorAssetRestoreParams{
		TenantID: tenant.String(), ArtifactHash: hash, Sha256: request.Sha256, AttemptID: uuid.NewString(),
		SourceSizeBytes: req.GetSizeBytes(), BackendID: asset.BackendID, PreviousObjectKey: asset.ActiveObjectKey,
		ActorUserID: ctxkeys.GetUserID(ctx), ExpiresAt: time.Now().Add(assetRestoreLifetime),
	}
	reservation.CandidateKey = control.FreezePublishKey(artifacts.CanonicalObjectKey(asset.ActiveObjectKey), reservation.AttemptID)
	if err = s.startOperatorRestore(ctx, reservation, asset.Format); err != nil {
		return nil, err
	}
	attempt, err = q.GetOperatorAssetRestoreForSource(ctx, request)
	if err != nil {
		return nil, s.operatorRestoreError("read reserved upload", err)
	}
	return s.resumeOperatorRestore(ctx, attempt, partSize, partCount)
}

// validateOperatorRestoreAsset checks the stored asset a backup replaces. A
// restore puts back the stored bytes, so the backup has the stored size; a
// repair publishes a different file of a VOD or chapter, whose size may differ.
func validateOperatorRestoreAsset(asset foghorndb.GetInspectedAssetRow, tenant, backend string, size int64, format string, repair bool) error {
	if asset.Status != "ready" || asset.SyncStatus != "synced" || asset.SyncRequestID != "" || asset.DtshSyncRequestID != "" ||
		asset.FederatedPointer || asset.BackendID != backend || (asset.ArtifactType != "vod" && asset.ArtifactType != "clip") {
		return status.Error(codes.FailedPrecondition, "restore requires a ready asset on this backend without a publication in progress")
	}
	if repair && asset.ArtifactType != "vod" {
		return status.Error(codes.FailedPrecondition, "repair applies to VODs and chapters, not clips")
	}
	if asset.Format == "" || format != asset.Format {
		return status.Error(codes.FailedPrecondition, "backup container must match the stored asset")
	}
	if !repair && (!asset.SizeBytes.Valid || asset.SizeBytes.Int64 != size) {
		return status.Error(codes.FailedPrecondition, "backup size and container must match the stored asset; a repaired file of another size needs --repair")
	}
	prefix := inspectedAssetPrefix(tenant, asset)
	file, within := strings.CutPrefix(asset.ActiveObjectKey, prefix)
	if prefix == "" || !within || !assetKeyComponent(file) {
		return status.Error(codes.FailedPrecondition, "restore requires a verified active media key")
	}
	return nil
}

// chapterServesCurrentVersion holds the chapter states in which no finalize
// attempt is building another version of the chapter's media.
var chapterServesCurrentVersion = map[string]bool{"finalized": true, "frozen": true, "reclaimed": true}

// replacesNodeCopies reports whether publishing replaces the media of a
// chapter whose complete node copies the replaced-version path can drop:
// every copy has a known size. The drop names the new stored object as well
// as its size, so a node drops a copy of the same size that it does not know
// to be the new object too.
func replacesNodeCopies(asset foghorndb.GetInspectedAssetRow, target foghorndb.GetOperatorRepairTargetRow, _ int64) bool {
	if target.OriginType != "dvr_chapter" || !chapterServesCurrentVersion[target.ChapterState] || !asset.SizeBytes.Valid {
		return false
	}
	for _, copySize := range target.CopySizes {
		if copySize <= 0 {
			return false
		}
	}
	return true
}

// operatorRestoreTargetError refuses a restore that complete node copies or a
// running chapter finalize would contradict, naming what the operator waits for.
func operatorRestoreTargetError(asset foghorndb.GetInspectedAssetRow, target foghorndb.GetOperatorRepairTargetRow, size int64, repair bool) error {
	if repair && target.OriginType == "dvr_chapter" && !chapterServesCurrentVersion[target.ChapterState] {
		return status.Error(codes.FailedPrecondition, "chapter is being finalized again; repair it once its finalize has ended")
	}
	if len(target.CopySizes) == 0 {
		return nil
	}
	switch {
	case !repair:
		return status.Error(codes.FailedPrecondition, "restore requires a storage-only asset with no complete edge copies")
	case replacesNodeCopies(asset, target, size):
		return nil
	case target.OriginType != "dvr_chapter":
		return status.Errorf(codes.FailedPrecondition,
			"repair of a VOD waits until no edge holds a complete copy (%d do): only a chapter's edge copies are dropped when its media is replaced", len(target.CopySizes))
	default:
		return status.Errorf(codes.FailedPrecondition,
			"repair waits until no edge holds a complete copy of unknown size (%d edges hold copies)", len(target.CopySizes))
	}
}

func (s *FoghornGRPCServer) startOperatorRestore(ctx context.Context, request foghorndb.ReserveOperatorAssetRestoreParams, format string) error {
	var created int64
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		var reserveErr error
		created, reserveErr = q.ReserveOperatorAssetRestore(ctx, request)
		if reserveErr != nil || created == 0 {
			return reserveErr
		}
		return q.RecordOperatorRestoreCandidate(ctx, foghorndb.RecordOperatorRestoreCandidateParams{TenantID: request.TenantID,
			ArtifactHash: request.ArtifactHash, AttemptID: request.AttemptID, CandidateKey: request.CandidateKey, BackendID: request.BackendID})
	})
	if err != nil {
		return s.operatorRestoreError("reserve upload", err)
	}
	if created == 0 {
		return nil
	}
	contentType := mime.TypeByExtension("." + format)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	uploadID, err := s.s3Client.CreateMultipartUpload(ctx, request.CandidateKey, contentType)
	if err == nil {
		err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			q := foghorndb.New(tx)
			count, setErr := q.SetOperatorRestoreUpload(ctx, foghorndb.SetOperatorRestoreUploadParams{
				TenantID: request.TenantID, ArtifactHash: request.ArtifactHash, AttemptID: request.AttemptID, UploadID: uploadID,
			})
			if setErr != nil {
				return setErr
			}
			if count != 1 {
				return errors.New("restore reservation no longer owns upload creation")
			}
			updated, ledgerErr := q.SetFreezeMultipartUpload(ctx, foghorndb.SetFreezeMultipartUploadParams{
				CandidateKey: request.CandidateKey, RequestID: request.AttemptID, TenantID: request.TenantID,
				UploadID: uploadID, ExpectedSizeBytes: request.SourceSizeBytes,
			})
			if ledgerErr == nil && updated != 1 {
				return errors.New("restore publication ledger is missing")
			}
			return ledgerErr
		})
	}
	if err == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	q := foghorndb.New(s.db)
	// An ambiguous commit may have stored the upload. Check the reservation
	// before aborting so the retry never receives URLs for an aborted upload.
	current, readErr := q.GetOperatorAssetRestoreAttempt(cleanup, foghorndb.GetOperatorAssetRestoreAttemptParams{
		TenantID: request.TenantID, ArtifactHash: request.ArtifactHash, AttemptID: request.AttemptID,
	})
	if uploadID != "" && readErr == nil && current.UploadID.String == uploadID {
		return nil
	}
	if uploadID != "" && readErr == nil {
		if abortErr := s.s3Client.AbortMultipartUpload(cleanup, request.CandidateKey, uploadID); abortErr != nil && !storage.IsNoSuchUpload(abortErr) {
			return s.operatorRestoreError("abort unissued upload", abortErr)
		}
	}
	if expireErr := q.ExpireOperatorRestoreReservation(cleanup, foghorndb.ExpireOperatorRestoreReservationParams{
		TenantID: request.TenantID, ArtifactHash: request.ArtifactHash, AttemptID: request.AttemptID,
	}); expireErr != nil {
		s.logger.WithError(expireErr).Warn("Could not release failed restore reservation")
	}
	return s.operatorRestoreError("start upload", err)
}

func (s *FoghornGRPCServer) resumeOperatorRestore(ctx context.Context, attempt foghorndb.FoghornOperatorAssetRestore, partSize int64, partCount int) (*foghornpb.BeginAssetRestoreResponse, error) {
	result := &foghornpb.BeginAssetRestoreResponse{AttemptId: attempt.AttemptID, PartSizeBytes: partSize}
	if attempt.CommittedAt.Valid {
		result.Status = "published"
		return result, nil
	}
	if !attempt.UploadID.Valid {
		return nil, status.Error(codes.Aborted, "restore upload is initializing; retry with the same source")
	}
	complete, size, _, err := s.s3Client.HeadObjectInfo(ctx, attempt.CandidateKey)
	if err != nil {
		return nil, s.operatorRestoreError("read upload candidate", err)
	}
	if complete && size == attempt.SourceSizeBytes {
		result.Status = "uploaded"
		return result, nil
	}
	parts, err := s.s3Client.ListUploadedParts(ctx, attempt.CandidateKey, attempt.UploadID.String)
	if err != nil {
		return nil, s.operatorRestoreError("read uploaded parts", err)
	}
	for _, part := range parts {
		if part.PartNumber >= 1 && part.PartNumber <= partCount && part.ETag != "" &&
			part.SizeBytes == min(partSize, attempt.SourceSizeBytes-int64(part.PartNumber-1)*partSize) {
			result.UploadedParts = append(result.UploadedParts, int32(part.PartNumber)) //nolint:gosec // bounded by MaxServerParts
		}
	}
	validFor := time.Until(attempt.ExpiresAt)
	if validFor < time.Second {
		return nil, status.Error(codes.FailedPrecondition, "restore attempt expired")
	}
	urls, err := s.s3Client.GeneratePresignedUploadParts(attempt.CandidateKey, attempt.UploadID.String, partCount, validFor)
	if err != nil {
		return nil, s.operatorRestoreError("sign upload parts", err)
	}
	result.Status = "uploading"
	for _, part := range urls {
		result.PartUrls = append(result.PartUrls, part.PresignedURL)
	}
	return result, nil
}

func (s *FoghornGRPCServer) CompleteAssetRestore(ctx context.Context, req *foghornpb.CompleteAssetRestoreRequest) (*foghornpb.CompleteAssetRestoreResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, tenantErr := uuid.Parse(req.GetTenantId())
	attemptID, attemptErr := uuid.Parse(req.GetAttemptId())
	hash := req.GetArtifactHash()
	if tenantErr != nil || attemptErr != nil || len(hash) > 32 || !assetKeyComponent(hash) {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant, asset hash or attempt ID")
	}
	if s.db == nil || s.s3Client == nil || s.localBackendID() == "" {
		return nil, status.Error(codes.Unavailable, "media storage unavailable")
	}
	attempt, err := foghorndb.New(s.db).GetOperatorAssetRestoreAttempt(ctx, foghorndb.GetOperatorAssetRestoreAttemptParams{
		TenantID: tenant.String(), ArtifactHash: hash, AttemptID: attemptID.String(),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "restore attempt not found")
	}
	if err != nil {
		return nil, s.operatorRestoreError("read attempt", err)
	}
	result := &foghornpb.CompleteAssetRestoreResponse{ArtifactHash: hash, Status: "published", SizeBytes: attempt.SourceSizeBytes, ActiveObjectKey: attempt.CandidateKey}
	if attempt.CommittedAt.Valid {
		return result, nil
	}
	if !attempt.UploadID.Valid || !time.Now().Before(attempt.ExpiresAt) || attempt.BackendID != s.localBackendID() {
		return nil, status.Error(codes.FailedPrecondition, "restore attempt has no current local upload")
	}
	if err = control.FinishArtifactMultipart(ctx, s.s3Client, attempt.CandidateKey, attempt.UploadID.String, attempt.SourceSizeBytes); err != nil {
		return nil, s.operatorRestoreError("complete candidate upload", err)
	}
	replaced, err := s.publishOperatorRestore(ctx, attempt, max(req.GetDurationMs(), 0), req.GetSegmentRepair())
	if err != nil {
		return nil, err
	}
	control.NotifyCatalogDirty()
	if replaced {
		failures := replaceNodeArtifactVersion(ctx, hash, tenant.String(), uint64(attempt.SourceSizeBytes), control.ObjectVersion(attempt.CandidateKey)) //nolint:gosec // source sizes are positive
		nodes := make([]string, 0, len(failures))
		for nodeID := range failures {
			nodes = append(nodes, nodeID)
		}
		slices.Sort(nodes)
		for _, nodeID := range nodes {
			s.logger.WithError(failures[nodeID]).WithFields(logging.Fields{"artifact_hash": hash, "target_node_id": nodeID}).
				Warn("Could not tell a node to drop the previous version of restored media")
			result.DropFailures = append(result.DropFailures, &foghornpb.AssetRestoreDropFailure{NodeId: nodeID, Error: failures[nodeID].Error()})
		}
		s.queueRepairedMediaIndex(ctx, tenant.String(), hash)
	}
	return result, nil
}

// queueRepairedMediaIndex queues the index of repaired media without waiting
// for the rebuild pass. An index job of the asset that is still active is
// reused instead; it was queued before the publish, so its index is refused
// and the rebuild pass queues the asset again after its retry window. Without
// a reported index version the rebuild pass queues it once a processing node
// reports one.
func (s *FoghornGRPCServer) queueRepairedMediaIndex(ctx context.Context, tenantID, hash string) {
	asset, err := foghorndb.New(s.db).GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenantID, ArtifactHash: hash})
	if err != nil {
		s.logger.WithError(err).WithField("artifact_hash", hash).Warn("Could not read repaired media to queue its index")
		return
	}
	version := state.DefaultManager().MediaIndexVersions()[asset.OriginClusterID][asset.Format]
	if version <= 0 {
		return
	}
	// Forced: the processing node may still hold the previous version's file and cached
	// resolutions, which a forced job of the repaired media's size drops before it indexes it.
	if err = jobs.QueueIndexJob(ctx, s.db, tenantID, hash, asset.ArtifactType, asset.Format, version, inspectedIndexJobMedia(asset), true, ""); err != nil {
		s.logger.WithError(err).WithField("artifact_hash", hash).Warn("Could not queue the index of repaired media")
	}
}

// replaceNodeArtifactVersion keeps every node copy that is not the published
// media out of routing and tells the nodes that may hold the tenant's media to
// drop such a copy, its index, the relay's block caches of the asset and the
// streams that read them. A node that misses the request and returns with
// a chapter's previous version is told again on its next report. The peer
// cells are told as well, for the nodes that relay the asset there, in the
// background: the publish recorded the fan-out, which runs again until the
// peer notices are recorded.
var replaceNodeArtifactVersion = func(ctx context.Context, hash, tenantID string, size uint64, objectVersion string) map[string]error {
	return control.ReplaceArtifactVersion(ctx, control.ReplacedVersionFanout{
		Hash: hash, TenantID: tenantID, SizeBytes: size, ObjectVersion: objectVersion,
	})
}

// publishOperatorRestore makes the verified candidate the asset's active media
// and reports whether it replaced a VOD's media, whose node copies, caches
// and running streams the caller then has dropped.
func (s *FoghornGRPCServer) publishOperatorRestore(ctx context.Context, restore foghorndb.FoghornOperatorAssetRestore, durationMs int64, segmentRepair bool) (bool, error) {
	var replaced bool
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		replaced = false
		q := foghorndb.New(tx)
		// Node inventory takes the same artifact lock before registering a copy.
		// Read after taking it so a just-committed copy participates in the fence.
		// The commit is written under it, so restores of the artifact commit in
		// the order they publish.
		if _, lockErr := q.LockOperatorStorageAuditArtifact(ctx, foghorndb.LockOperatorStorageAuditArtifactParams{
			TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash, BackendID: restore.BackendID,
		}); lockErr != nil {
			return lockErr
		}
		committed, markErr := q.MarkOperatorRestoreCommitted(ctx, foghorndb.MarkOperatorRestoreCommittedParams{
			TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash, AttemptID: restore.AttemptID, ActorUserID: ctxkeys.GetUserID(ctx),
			SegmentRepair: segmentRepair,
		})
		if markErr != nil {
			return markErr
		}
		if committed != 1 {
			current, readErr := q.GetOperatorAssetRestoreAttempt(ctx, foghorndb.GetOperatorAssetRestoreAttemptParams{
				TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash, AttemptID: restore.AttemptID,
			})
			if readErr == nil && current.CommittedAt.Valid {
				return nil
			}
			return status.Error(codes.Aborted, "restore attempt expired or changed")
		}
		asset, readErr := q.GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash})
		if readErr != nil {
			return readErr
		}
		target, readErr := q.GetOperatorRepairTarget(ctx, foghorndb.GetOperatorRepairTargetParams{TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash})
		if readErr != nil {
			return readErr
		}
		resized := !asset.SizeBytes.Valid || asset.SizeBytes.Int64 != restore.SourceSizeBytes
		if resized && (asset.ArtifactType != "vod" || (target.OriginType == "dvr_chapter" && !chapterServesCurrentVersion[target.ChapterState])) {
			return status.Error(codes.Aborted, "asset publication changed during repair")
		}
		s3URL := s.s3Client.BuildS3URL(restore.CandidateKey)
		published, writeErr := q.PublishOperatorRestore(ctx, foghorndb.PublishOperatorRestoreParams{
			TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash, BackendID: restore.BackendID, CandidateKey: restore.CandidateKey,
			SizeBytes: restore.SourceSizeBytes, DurationMs: durationMs, S3Url: s3URL,
			PreviousKey: restore.PreviousObjectKey, PreviousIndexKey: asset.ActiveDtshKey,
			AllowEdgeCopies: replacesNodeCopies(asset, target, restore.SourceSizeBytes),
		})
		if writeErr != nil {
			return writeErr
		}
		if published != 1 {
			return status.Error(codes.Aborted, "asset publication or edge copies changed during restore")
		}
		if recordErr := q.RecordOperatorRestoreDurations(ctx, foghorndb.RecordOperatorRestoreDurationsParams{
			TenantID: restore.TenantID, ArtifactHash: restore.ArtifactHash, AttemptID: restore.AttemptID,
			RestoredDurationMs: durationMs, ReplacedDurationMs: asset.DurationMs,
		}); recordErr != nil {
			return recordErr
		}
		if asset.ArtifactType == "vod" {
			if metaErr := q.UpsertSyncedVODObjectKey(ctx, foghorndb.UpsertSyncedVODObjectKeyParams{
				ArtifactHash: restore.ArtifactHash, S3Key: sql.NullString{String: restore.CandidateKey, Valid: true},
			}); metaErr != nil {
				return metaErr
			}
			if durationMs > 0 && durationMs <= math.MaxInt32 {
				if metaErr := q.SetOperatorRestoreVODDuration(ctx, foghorndb.SetOperatorRestoreVODDurationParams{
					ArtifactHash: restore.ArtifactHash, DurationMs: int32(durationMs),
				}); metaErr != nil {
					return metaErr
				}
			}
		}
		// Every publish writes a new stored object, so the media is replaced
		// whatever its size: nodes and peer cells drop what they hold of the
		// previous object.
		replaced = asset.ArtifactType == "vod"
		if replaced {
			// The fan-out to this cell's nodes and the peer cells is recorded
			// with the publish, so a restart before the telling loses nothing.
			if fanErr := q.RecordReplacedVersionFanout(ctx, foghorndb.RecordReplacedVersionFanoutParams{
				ArtifactHash: restore.ArtifactHash, TenantID: restore.TenantID, CurrentSizeBytes: restore.SourceSizeBytes,
				CurrentObjectVersion: control.ObjectVersion(restore.CandidateKey), State: "pending",
			}); fanErr != nil {
				return fanErr
			}
		}
		if resized {
			// The lifecycle state carries the size the analytics and storage
			// views report; no public event announces replaced media.
			size, now := uint64(restore.SourceSizeBytes), time.Now().Unix() //nolint:gosec // source sizes are positive
			lifecycle := &ipcpb.VodLifecycleData{
				Status: ipcpb.VodLifecycleData_STATUS_COMPLETED, VodHash: restore.ArtifactHash, TenantId: &restore.TenantID,
				SizeBytes: &size, S3Url: &s3URL, CompletedAt: &now,
			}
			if durationMs > 0 {
				lifecycle.DurationMs = &durationMs
			}
			if enqueueErr := artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, lifecycle); enqueueErr != nil {
				return enqueueErr
			}
		}
		oldIndex := asset.ActiveDtshKey
		if oldIndex == "" && asset.DtshSynced {
			oldIndex = restore.PreviousObjectKey + ".dtsh"
		}
		for _, key := range []string{restore.PreviousObjectKey, oldIndex} {
			if key == "" || key == asset.OriginalKey || key == restore.CandidateKey {
				continue
			}
			if queueErr := q.EnqueueOwnedStagingCleanup(ctx, foghorndb.EnqueueOwnedStagingCleanupParams{
				ObjectKey: key, BackendID: sql.NullString{String: restore.BackendID, Valid: true},
			}); queueErr != nil {
				return queueErr
			}
		}
		return q.DeleteFreezePublicationLedgerKeys(ctx, []string{restore.CandidateKey})
	})
	if err == nil || status.Code(err) == codes.Aborted {
		return replaced, err
	}
	return false, s.operatorRestoreError("publish verified candidate", err)
}

func (s *FoghornGRPCServer) operatorRestoreError(step string, err error) error {
	s.logger.WithError(err).WithField("step", step).Error("Media restore failed")
	return status.Error(codes.Unavailable, "media restore failed: "+step)
}
