package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// mediaRestorer registers media again at Commodore.
type mediaRestorer interface {
	RestoreExpiredMedia(ctx context.Context, req *commodorepb.RestoreExpiredMediaRequest) (*commodorepb.RestoreExpiredMediaResponse, error)
}

// expiredMediaRestorer is nil when this cell has no Commodore connection.
var expiredMediaRestorer = func() mediaRestorer {
	if control.CommodoreClient == nil {
		return nil
	}
	return control.CommodoreClient
}

type undeleteItem struct {
	media     *commodorepb.ExpiredMedia
	proof     control.ProvenChapter
	deletedAt time.Time
	size      int64
	keys      [2]string // media, index
	backend   string
	// failure is why the processing of this clip or upload failed.
	failure string
	// indexMissing makes the cell build the index again.
	indexMissing bool
}

type undeletePlan struct {
	root     foghorndb.GetUndeleteCandidateRow
	question *commodorepb.MediaRetentionQuestion
	items    []undeleteItem
	refused  []*foghornpb.UndeleteRefusal
}

func (s *FoghornGRPCServer) UndeleteAsset(ctx context.Context, req *foghornpb.UndeleteAssetRequest) (*foghornpb.UndeleteAssetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	if err != nil || len(req.GetArtifactHash()) > 32 || !assetKeyComponent(req.GetArtifactHash()) {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant or artifact hash")
	}
	restorer := expiredMediaRestorer()
	if s.db == nil || s.s3Client == nil || restorer == nil {
		return nil, status.Error(codes.Unavailable, "database, storage or Commodore not configured")
	}
	inactive, err := foghorndb.New(s.db).IsTenantInactiveInCell(ctx, tenant.String())
	if err != nil {
		s.logger.WithError(err).Error("Reading the account's state before an undelete failed")
		return nil, status.Error(codes.Internal, "could not read the account's state")
	}
	if inactive {
		return nil, status.Error(codes.FailedPrecondition, "the account is closed or suspended; its media is not brought back")
	}
	plan, err := s.planUndelete(ctx, tenant.String(), req.GetArtifactHash())
	if err != nil {
		if status.Code(err) != codes.Unknown {
			return nil, err
		}
		s.logger.WithError(err).Error("Planning an undelete failed")
		return nil, status.Error(codes.Internal, "could not read the deleted asset")
	}
	report := &foghornpb.UndeleteAssetResponse{ArtifactHash: plan.root.ArtifactHash, ArtifactType: plan.root.ArtifactType, Refused: plan.refused}
	if len(plan.items) == 0 {
		if plan.root.Status == "deleted" && len(plan.refused) == 0 {
			return nil, status.Error(codes.FailedPrecondition, "the recording has no chapters to bring back")
		}
		return report, nil
	}

	// Commodore registers first: it owns the choice and the playback IDs, and a
	// repeated call finds what an interrupted one registered. The rows here stay
	// deleted, and so found by a repeat, until their own transaction.
	call := &commodorepb.RestoreExpiredMediaRequest{
		TenantId: tenant.String(), SourceClusterId: plan.root.OriginClusterID, DryRun: !req.GetApply(), Retention: plan.question,
	}
	for _, item := range plan.items {
		call.Assets = append(call.Assets, item.media)
	}
	registered, err := restorer.RestoreExpiredMedia(ctx, call)
	if err != nil {
		return nil, status.Errorf(status.Code(err), "register the media again: %s", status.Convert(err).Message())
	}
	if len(registered.GetAssets()) != len(plan.items) {
		return nil, status.Error(codes.Internal, "Commodore answered for another set of media")
	}
	report.RetentionUntil = registered.GetRetentionUntil()
	for i, item := range plan.items {
		identity := registered.GetAssets()[i]
		report.Media = append(report.Media, &foghornpb.UndeletedMedia{
			ArtifactHash: item.media.GetArtifactHash(), ArtifactType: item.media.GetArtifactType(), ChapterId: item.media.GetChapterId(),
			StartMs: item.proof.StartMs, EndMs: item.proof.EndMs, SizeBytes: item.size,
			PlaybackId: identity.GetPlaybackId(), PlaybackIdKept: identity.GetPlaybackIdKept(), ProcessingError: item.failure,
		})
	}
	if !req.GetApply() {
		return report, nil
	}
	if err := s.applyUndelete(ctx, tenant.String(), plan, registered); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.Aborted, "the asset changed meanwhile; repeat the command")
		}
		s.logger.WithError(err).WithField("artifact_hash", plan.root.ArtifactHash).Error("Undeleting an asset failed")
		return nil, status.Error(codes.Internal, "the media is registered but its cell could not restore it; repeat the command")
	}
	control.NotifyCatalogDirty()
	report.Applied = true
	s.logger.WithFields(logging.Fields{
		"tenant_id": tenant.String(), "artifact_hash": plan.root.ArtifactHash, "media": len(plan.items), "operator_id": ctxkeys.GetUserID(ctx),
	}).Info("Media deleted by retention was brought back")
	return report, nil
}

func (s *FoghornGRPCServer) planUndelete(ctx context.Context, tenant, hash string) (undeletePlan, error) {
	q := foghorndb.New(s.db)
	// Classification records which deletions somebody asked for.
	if _, err := control.ClassifyDeletedArtifacts(ctx, s.db, tenant); err != nil {
		return undeletePlan{}, err
	}
	root, err := q.GetUndeleteCandidate(ctx, foghorndb.GetUndeleteCandidateParams{TenantID: tenant, ArtifactHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return undeletePlan{}, status.Error(codes.NotFound, "asset not found for this tenant on this cell")
	}
	if err != nil {
		return undeletePlan{}, err
	}
	if root.OriginType == "dvr_chapter" {
		if root, err = s.recordingOfChapter(ctx, q, tenant, root); err != nil {
			return undeletePlan{}, err
		}
	}
	if root.Status == "deleted" && root.DeletionCause == "" {
		return undeletePlan{}, status.Error(codes.FailedPrecondition, "nothing shows whether retention or a request deleted the asset; its media stays, but it cannot be brought back")
	}
	if root.Status == "deleted" && root.DeletionCause != control.DeletionCauseRetention {
		return undeletePlan{}, status.Error(codes.FailedPrecondition, "the asset was deleted on request, not by retention")
	}
	plan := undeletePlan{root: root, question: &commodorepb.MediaRetentionQuestion{
		ArtifactHash: root.ArtifactHash, ArtifactType: root.ArtifactType, StreamInternalName: root.StreamInternalName,
		AnchorAt: optionalTimestamp(root.CreatedAt), RetentionUntil: optionalTimestamp(root.RetentionUntil),
	}}
	if root.ArtifactType != "dvr" {
		if root.Status != "deleted" {
			return plan, nil
		}
		key := root.ActiveObjectKey
		if key == "" {
			key = root.VodKey
		}
		plan.items = []undeleteItem{{media: rootMedia(root), deletedAt: root.UpdatedAt.Time, size: root.SizeBytes.Int64, keys: [2]string{key, root.ActiveDtshKey}, backend: root.BackendID, failure: root.ErrorMessage}}
		if err = s.checkUndeleteObjects(ctx, &plan); err != nil {
			return undeletePlan{}, err
		}
		return plan, attachReplacedIDs(ctx, q, tenant, &plan)
	}

	if root.EndedAt.Valid {
		plan.question.AnchorAt = timestamppb.New(root.EndedAt.Time)
	}
	chapters, unproven, err := s.deletedChaptersOfRecording(ctx, q, tenant, root.ArtifactHash, root.StreamInternalName)
	if err != nil {
		return undeletePlan{}, err
	}
	for _, unknown := range unproven {
		plan.refused = append(plan.refused, &foghornpb.UndeleteRefusal{ArtifactHash: unknown, Reason: "a deleted chapter of this stream, but its ID does not follow from any of its recordings"})
	}
	for _, chapter := range chapters {
		row := chapter.row
		if row.DeletionCause != "retention" {
			plan.refused = append(plan.refused, &foghornpb.UndeleteRefusal{ArtifactHash: row.ArtifactHash, Reason: "deleted on request, not by retention"})
			continue
		}
		plan.items = append(plan.items, undeleteItem{
			media: &commodorepb.ExpiredMedia{
				ArtifactHash: row.ArtifactHash, ArtifactType: "chapter", InternalName: row.InternalName, StreamInternalName: root.StreamInternalName,
				UserId: row.UserID, CreatedAt: optionalTimestamp(row.CreatedAt), StorageClusterId: row.StorageClusterID,
				ChapterId: chapter.proof.ChapterID, RecordingHash: root.ArtifactHash, StartMs: chapter.proof.StartMs, DurationMs: row.DurationMs,
			},
			proof: chapter.proof, deletedAt: row.UpdatedAt.Time, size: row.SizeBytes.Int64,
			keys: [2]string{row.ActiveObjectKey, row.ActiveDtshKey}, backend: row.BackendID,
		})
	}
	if err := s.checkUndeleteObjects(ctx, &plan); err != nil {
		return undeletePlan{}, err
	}
	// The media of a recording is in its chapters: without one there is nothing
	// to bring the recording back for.
	if len(plan.items) > 0 && root.Status == "deleted" {
		plan.items = slices.Insert(plan.items, 0, undeleteItem{media: rootMedia(root), deletedAt: root.UpdatedAt.Time, size: root.SizeBytes.Int64})
	}
	return plan, attachReplacedIDs(ctx, q, tenant, &plan)
}

func rootMedia(root foghorndb.GetUndeleteCandidateRow) *commodorepb.ExpiredMedia {
	media := &commodorepb.ExpiredMedia{
		ArtifactHash: root.ArtifactHash, ArtifactType: root.ArtifactType, InternalName: root.InternalName, StreamInternalName: root.StreamInternalName,
		UserId: root.UserID, CreatedAt: optionalTimestamp(root.CreatedAt), StorageClusterId: root.StorageClusterID, DurationMs: root.DurationMs,
		Title: root.Title, Description: root.Description, Filename: root.Filename, ContentType: root.ContentType,
	}
	started := root.StartedAt
	if !started.Valid {
		started = root.CreatedAt
	}
	media.StartMs = started.Time.UnixMilli()
	return media
}

// checkUndeleteObjects keeps the items whose media is in storage with its
// recorded size and reports the others with the object to put back. A lookup that fails is an error: absence was not shown.
func (s *FoghornGRPCServer) checkUndeleteObjects(ctx context.Context, plan *undeletePlan) error {
	heads := make([]*foghornpb.InspectedObjectHead, 0, 2*len(plan.items))
	for _, item := range plan.items {
		for _, key := range item.keys {
			head := &foghornpb.InspectedObjectHead{Key: key}
			switch {
			case key == "":
				head.Error = "none"
			case s.localBackendID() == "" || item.backend != s.localBackendID():
				return status.Errorf(codes.FailedPrecondition, "%s is stored on a backend this cell cannot read", item.media.GetArtifactHash())
			}
			heads = append(heads, head)
		}
	}
	s.headObjects(ctx, heads)
	kept := plan.items[:0]
	for i, item := range plan.items {
		media, index := heads[2*i], heads[2*i+1]
		if item.keys[0] != "" && media.GetError() != "" {
			return status.Errorf(codes.Unavailable, "could not look up %s: %s", item.keys[0], media.GetError())
		}
		refusal := &foghornpb.UndeleteRefusal{ArtifactHash: item.media.GetArtifactHash()}
		switch {
		case item.keys[0] == "" || item.size <= 0:
			refusal.Reason = "the place or the size of its media is not recorded, so its object cannot be checked"
		case !media.GetExists():
			refusal.Reason, refusal.NeedsReupload = "object missing, needs re-upload", true
		case media.GetSizeBytes() != item.size:
			refusal.Reason, refusal.NeedsReupload = fmt.Sprintf("object has %d bytes, needs re-upload", media.GetSizeBytes()), true
		}
		if refusal.Reason != "" {
			if refusal.NeedsReupload {
				refusal.ObjectKey, refusal.ObjectUrl, refusal.ExpectedSizeBytes = item.keys[0], s.s3Client.BuildS3URL(item.keys[0]), item.size
			}
			plan.refused = append(plan.refused, refusal)
			continue
		}
		item.indexMissing = item.keys[1] == "" || (index.GetError() == "" && !index.GetExists())
		kept = append(kept, item)
	}
	plan.items = kept
	return nil
}

func attachReplacedIDs(ctx context.Context, q *foghorndb.Queries, tenant string, plan *undeletePlan) error {
	hashes := make([]string, 0, len(plan.items))
	for _, item := range plan.items {
		hashes = append(hashes, item.media.GetArtifactHash())
	}
	rows, err := q.ListReplacedArtifactIDs(ctx, foghorndb.ListReplacedArtifactIDsParams{TenantID: tenant, ArtifactHashes: hashes})
	if err != nil {
		return err
	}
	ids := make(map[string]string, len(rows))
	for _, row := range rows {
		ids[row.ArtifactHash] = row.ArtifactID
	}
	for _, item := range plan.items {
		item.media.ArtifactId = ids[item.media.GetArtifactHash()]
	}
	return nil
}

type deletedChapter struct {
	row   foghorndb.ListDeletedChaptersOfStreamRow
	proof control.ProvenChapter
}

// deletedChaptersOfRecording returns the deleted chapters whose ID follows from
// the recording, in playing order, and the hashes of the ones that no recording
// of the stream accounts for.
func (s *FoghornGRPCServer) deletedChaptersOfRecording(ctx context.Context, q *foghorndb.Queries, tenant, recording, stream string) ([]deletedChapter, []string, error) {
	rows, err := q.ListDeletedChaptersOfStream(ctx, foghorndb.ListDeletedChaptersOfStreamParams{TenantID: tenant, StreamInternalName: stream})
	if err != nil || len(rows) == 0 {
		return nil, nil, err
	}
	proofs, err := control.RecordingChapterIDs(ctx, s.db, recording)
	if err != nil {
		return nil, nil, err
	}
	recordings := control.NewChapterRecordings(s.db)
	var chapters []deletedChapter
	var unproven []string
	for _, row := range rows {
		if proof, ok := proofs[row.ChapterID]; ok {
			chapters = append(chapters, deletedChapter{row: row, proof: proof})
			continue
		}
		_, elsewhere, err := recordings.Of(ctx, tenant, stream, row.ChapterID)
		if err != nil {
			return nil, nil, err
		}
		if !elsewhere {
			unproven = append(unproven, row.ArtifactHash)
		}
	}
	slices.SortFunc(chapters, func(a, b deletedChapter) int { return int(a.proof.StartMs/1000 - b.proof.StartMs/1000) })
	return chapters, unproven, nil
}

// recordingOfChapter finds the recording a deleted chapter's ID follows from.
func (s *FoghornGRPCServer) recordingOfChapter(ctx context.Context, q *foghorndb.Queries, tenant string, chapter foghorndb.GetUndeleteCandidateRow) (foghorndb.GetUndeleteCandidateRow, error) {
	recording, ok, err := control.NewChapterRecordings(s.db).Of(ctx, tenant, chapter.StreamInternalName, chapter.OriginID)
	if err != nil {
		return foghorndb.GetUndeleteCandidateRow{}, err
	}
	if ok {
		return q.GetUndeleteCandidate(ctx, foghorndb.GetUndeleteCandidateParams{TenantID: tenant, ArtifactHash: recording.ArtifactHash})
	}
	return foghorndb.GetUndeleteCandidateRow{}, status.Errorf(codes.FailedPrecondition, "chapter %s does not follow from any recording of its stream on this cell, so it cannot be linked", chapter.OriginID)
}

func (s *FoghornGRPCServer) applyUndelete(ctx context.Context, tenant string, plan undeletePlan, registered *commodorepb.RestoreExpiredMediaResponse) error {
	until := sql.NullTime{}
	if registered.GetRetentionUntil() != nil {
		until = sql.NullTime{Time: registered.GetRetentionUntil().AsTime(), Valid: true}
	}
	return database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := foghorndb.New(tx)
		if err := control.LockDVRChapterMutationTx(ctx, tx, plan.root.ArtifactHash); err != nil {
			return err
		}
		for i, item := range plan.items {
			hash := item.media.GetArtifactHash()
			if _, err := q.UndeleteArtifact(ctx, foghorndb.UndeleteArtifactParams{
				RetentionUntil: until, IndexMissing: item.indexMissing, ArtifactHash: hash, TenantID: tenant, DeletedAt: item.deletedAt,
			}); err != nil {
				return err
			}
			if item.media.GetArtifactType() == "chapter" {
				if err := q.RebuildDVRChapter(ctx, foghorndb.RebuildDVRChapterParams{
					ChapterID: item.proof.ChapterID, ArtifactHash: plan.root.ArtifactHash, Mode: item.proof.Mode, IntervalSeconds: item.proof.IntervalSeconds,
					StartMs: item.proof.StartMs, EndMs: item.proof.EndMs, PlaybackArtifactHash: hash,
					PlaybackID: registered.GetAssets()[i].GetPlaybackId(), TenantID: tenant,
				}); err != nil {
					return err
				}
			}
			if err := enqueueUndeleted(ctx, tx, tenant, plan.root, item, until); err != nil {
				return err
			}
		}
		return nil
	})
}

// enqueueUndeleted tells analytics that the asset is there again.
func enqueueUndeleted(ctx context.Context, tx *sql.Tx, tenant string, root foghorndb.GetUndeleteCandidateRow, item undeleteItem, until sql.NullTime) error {
	hash, size, userID := item.media.GetArtifactHash(), uint64(max(item.size, 0)), item.media.GetUserId()
	synced, finalized := true, true
	var expires *int64
	if until.Valid {
		unix := until.Time.Unix()
		expires = &unix
	}
	switch item.media.GetArtifactType() {
	case "dvr":
		data := &ipcpb.DVRLifecycleData{
			Status: ipcpb.DVRLifecycleData_STATUS_STOPPED, DvrHash: hash, TenantId: &tenant, UserId: &userID, SizeBytes: &size,
			StreamInternalName: &root.StreamInternalName, StreamId: &root.StreamID, OriginClusterId: &root.OriginClusterID,
			ExpiresAt: expires, IsSynced: &synced, IsFinalized: &finalized,
		}
		if root.StartedAt.Valid && root.EndedAt.Valid {
			started, ended := root.StartedAt.Time.Unix(), root.EndedAt.Time.Unix()
			data.StartedAt, data.EndedAt = &started, &ended
		}
		return artifactoutbox.EnqueueDVRLifecycleTx(ctx, tx, data)
	case "clip":
		stage, failure := ipcpb.ClipLifecycleData_STAGE_DONE, (*string)(nil)
		if item.failure != "" {
			stage, failure = ipcpb.ClipLifecycleData_STAGE_FAILED, &item.failure
		}
		return artifactoutbox.EnqueueClipLifecycleTx(ctx, tx, &ipcpb.ClipLifecycleData{
			Stage: stage, Error: failure, ClipHash: hash, TenantId: &tenant, UserId: &userID, SizeBytes: &size,
			StreamInternalName: &root.StreamInternalName, StreamId: &root.StreamID, OriginClusterId: &root.OriginClusterID,
			ExpiresAt: expires, IsSynced: &synced, IsFinalized: &finalized,
		})
	default:
		state, failure := ipcpb.VodLifecycleData_STATUS_COMPLETED, (*string)(nil)
		if item.failure != "" {
			state, failure = ipcpb.VodLifecycleData_STATUS_FAILED, &item.failure
		}
		return artifactoutbox.EnqueueVodLifecycleTx(ctx, tx, &ipcpb.VodLifecycleData{
			Status: state, Error: failure, VodHash: hash, TenantId: &tenant, UserId: &userID, SizeBytes: &size,
			OriginClusterId: &root.OriginClusterID, ExpiresAt: expires, IsSynced: &synced, IsFinalized: &finalized,
		})
	}
}
