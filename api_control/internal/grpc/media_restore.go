package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxRestoredMedia = 2000

// maxArtifactHashLength is the width of commodore.artifact_catalog_tombstones.artifact_hash.
const maxArtifactHashLength = 32

// errRestoreDryRun rolls a completed dry run back.
var errRestoreDryRun = errors.New("dry run")

// ResolveDeletedArtifact names the catalog deletions recorded for an artifact
// hash across tenants. Only a service may ask: the answer crosses tenants. A
// key longer than an artifact hash, such as a stream's UUID, has none.
func (s *CommodoreServer) ResolveDeletedArtifact(ctx context.Context, req *commodorepb.ResolveDeletedArtifactRequest) (*commodorepb.ResolveDeletedArtifactResponse, error) {
	if err := requireServiceAuthentication(ctx, "ResolveDeletedArtifact"); err != nil {
		return nil, err
	}
	hash := strings.TrimSpace(req.GetArtifactHash())
	if hash == "" {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash is required")
	}
	if len(hash) > maxArtifactHashLength {
		return &commodorepb.ResolveDeletedArtifactResponse{}, nil
	}
	var rows []commodoredb.ListArtifactCatalogTombstonesByHashRow
	if err := s.retryPostgres(ctx, func() error {
		var err error
		rows, err = commodoredb.New(s.db).ListArtifactCatalogTombstonesByHash(ctx, hash)
		return err
	}); err != nil {
		s.logger.WithError(err).Error("Read catalog deletions of an artifact failed")
		return nil, status.Error(codes.Internal, "could not read catalog deletions")
	}
	resp := &commodorepb.ResolveDeletedArtifactResponse{}
	for _, row := range rows {
		resp.Deleted = append(resp.Deleted, &commodorepb.DeletedArtifact{
			TenantId: row.TenantID, Kind: row.Kind, OriginClusterId: row.OriginClusterID, DeletedAt: timestamppb.New(row.DeletedAt),
		})
	}
	return resp, nil
}

// RestoreExpiredMedia registers media again that retention deleted against the
// customer's choice, with its original playback ID and routing name.
func (s *CommodoreServer) RestoreExpiredMedia(ctx context.Context, req *commodorepb.RestoreExpiredMediaRequest) (*commodorepb.RestoreExpiredMediaResponse, error) {
	if err := requireServiceAuthentication(ctx, "RestoreExpiredMedia"); err != nil {
		return nil, err
	}
	tenantID, cluster := req.GetTenantId(), strings.TrimSpace(req.GetSourceClusterId())
	if _, err := uuid.Parse(tenantID); err != nil || cluster == "" || req.GetRetention() == nil || len(req.GetAssets()) == 0 || len(req.GetAssets()) > maxRestoredMedia {
		return nil, status.Error(codes.InvalidArgument, "tenant_id, source_cluster_id, retention and at most 2000 assets are required")
	}
	rows, err := s.retentionChoiceRows(ctx, tenantID, []*commodorepb.MediaRetentionQuestion{req.GetRetention()})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read retention choice: %v", err)
	}
	decision, err := s.answerRetention(ctx, newRetentionSweepPass(), tenantID, req.GetRetention(), rows)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "the customer's retention choice is unknown: %v", err)
	}
	if decision.until.Valid && !decision.until.Time.After(time.Now()) {
		return nil, status.Errorf(codes.FailedPrecondition, "the customer's retention ended on %s; the media was deleted as chosen", decision.until.Time.UTC().Format(time.RFC3339))
	}

	var resp *commodorepb.RestoreExpiredMediaResponse
	err = s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "restore begin: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "restore commit: %v", err) },
		func(tx *sql.Tx) error {
			resp = &commodorepb.RestoreExpiredMediaResponse{}
			if decision.until.Valid {
				resp.RetentionUntil = timestamppb.New(decision.until.Time)
			}
			q := commodoredb.New(tx)
			// The lock keeps the account from closing before this commits.
			if stateErr := q.EnsureTenantAccountState(ctx, tenantID); stateErr != nil {
				return txStatus(status.Errorf(codes.Internal, "restore account state: %v", stateErr), stateErr)
			}
			closed, stateErr := q.LockTenantAccountState(ctx, tenantID)
			if stateErr != nil {
				return txStatus(status.Errorf(codes.Internal, "restore account state: %v", stateErr), stateErr)
			}
			if closed.Valid {
				return status.Error(codes.FailedPrecondition, "the account is closed; its media is not brought back")
			}
			restore := mediaRestore{q: q, tx: tx, tenantID: tenantID, cluster: cluster, decision: decision}
			for _, asset := range req.GetAssets() {
				restored, registerErr := restore.register(ctx, asset)
				if registerErr != nil {
					return registerErr
				}
				if req.GetDryRun() && !restored.GetPlaybackIdKept() && !restored.GetAlreadyRegistered() {
					restored.PlaybackId = ""
				}
				resp.Assets = append(resp.Assets, restored)
			}
			if req.GetDryRun() {
				return errRestoreDryRun
			}
			return nil
		})
	if err != nil && !errors.Is(err, errRestoreDryRun) {
		return nil, err
	}
	return resp, nil
}

type mediaRestore struct {
	q                 *commodoredb.Queries
	tx                *sql.Tx
	tenantID, cluster string
	decision          retentionDecision
}

func (r *mediaRestore) register(ctx context.Context, asset *commodorepb.ExpiredMedia) (*commodorepb.RestoredMedia, error) {
	hash, kind := asset.GetArtifactHash(), asset.GetArtifactType()
	catalogKind := kind
	switch kind {
	case "dvr", "clip", "vod":
	case "chapter":
		catalogKind = "vod"
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported artifact type %q", kind)
	}
	if hash == "" || asset.GetCreatedAt() == nil {
		return nil, status.Error(codes.InvalidArgument, "artifact_hash and created_at are required")
	}
	// The lock every catalog projection of this artifact takes.
	if err := r.q.LockArtifactCreationIdentity(ctx, r.tenantID+":"+catalogKind+":"+hash); err != nil {
		return nil, txStatus(status.Errorf(codes.Internal, "restore lock: %v", err), err)
	}
	playbackID, err := r.q.GetRegisteredMediaPlaybackID(ctx, commodoredb.GetRegisteredMediaPlaybackIDParams{TenantID: r.tenantID, ArtifactHash: hash})
	if err == nil {
		return &commodorepb.RestoredMedia{ArtifactHash: hash, PlaybackId: playbackID, PlaybackIdKept: true, AlreadyRegistered: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, txStatus(status.Errorf(codes.Internal, "restore read %s: %v", hash, err), err)
	}

	previous, err := r.previousIdentity(ctx, asset)
	if err != nil {
		return nil, err
	}
	restored := &commodorepb.RestoredMedia{ArtifactHash: hash, PlaybackId: previous.playbackID, PlaybackIdKept: previous.playbackID != ""}
	if restored.PlaybackId == "" {
		if restored.PlaybackId, err = generateArtifactPlaybackID(); err != nil {
			return nil, status.Errorf(codes.Internal, "generate playback ID: %v", err)
		}
	}
	revision, err := r.clearDeletion(ctx, catalogKind, hash)
	if err != nil {
		return nil, err
	}
	if err := r.insert(ctx, asset, previous, restored.GetPlaybackId(), revision); err != nil {
		return nil, err
	}
	return restored, nil
}

type previousMediaIdentity struct {
	artifactID, playbackID, internalName, userID string
	// restrict is set when the media was protected, or when it is an upload
	// whose access is no longer recorded.
	restrict bool
}

// previousIdentity reads what the deleted artifact's own signed authority says
// about it.
func (r *mediaRestore) previousIdentity(ctx context.Context, asset *commodorepb.ExpiredMedia) (previousMediaIdentity, error) {
	previous := previousMediaIdentity{internalName: asset.GetInternalName(), userID: asset.GetUserId(), restrict: asset.GetArtifactType() == "vod"}
	if asset.GetArtifactId() == "" {
		return previous, nil
	}
	payloads, err := r.q.ListMediaAuthorityPayloads(ctx, sharedauthority.ArtifactAuthorityID(asset.GetArtifactId()))
	if err != nil {
		return previous, txStatus(status.Errorf(codes.Internal, "read previous identity of %s: %v", asset.GetArtifactHash(), err), err)
	}
	for i, payload := range payloads {
		authority := &mediaauthoritypb.MediaObjectAuthority{}
		if err := proto.Unmarshal(payload, authority); err != nil {
			return previous, status.Errorf(codes.Internal, "decode previous identity of %s: %v", asset.GetArtifactHash(), err)
		}
		if authority.GetTenantId() != r.tenantID || authority.GetArtifact().GetArtifactHash() != asset.GetArtifactHash() {
			return previous, status.Errorf(codes.FailedPrecondition, "catalog ID %s does not belong to asset %s", asset.GetArtifactId(), asset.GetArtifactHash())
		}
		if i == 0 {
			previous.artifactID, previous.playbackID = asset.GetArtifactId(), authority.GetPlaybackId()
			previous.internalName, previous.userID = authority.GetInternalName(), authority.GetUserId()
		}
		// A deletion replaces the policy, so access is the last active version's.
		if authority.GetLifecycle() == mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
			previous.restrict = authority.GetPlaybackPolicy().GetKind() != mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_PUBLIC
			break
		}
	}
	return previous, nil
}

// clearDeletion removes the deletion marker and returns its revision. The new
// row starts there, so a repeated delivery of that deletion stays stale and the
// cell's next snapshot applies.
func (r *mediaRestore) clearDeletion(ctx context.Context, kind, hash string) (sql.NullInt64, error) {
	marker, err := r.q.GetArtifactCatalogTombstoneForUpdate(ctx, commodoredb.GetArtifactCatalogTombstoneForUpdateParams{TenantID: r.tenantID, Kind: kind, AssetKey: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullInt64{}, nil
	}
	if err != nil {
		return sql.NullInt64{}, txStatus(status.Errorf(codes.Internal, "read deletion of %s: %v", hash, err), err)
	}
	if marker.OriginClusterID != r.cluster {
		return sql.NullInt64{}, status.Errorf(codes.PermissionDenied, "asset %s was deleted by cluster %q, not %q", hash, marker.OriginClusterID, r.cluster)
	}
	if err := r.q.ClearArtifactCatalogTombstone(ctx, commodoredb.ClearArtifactCatalogTombstoneParams{TenantID: r.tenantID, Kind: kind, AssetKey: hash}); err != nil {
		return sql.NullInt64{}, txStatus(status.Errorf(codes.Internal, "clear deletion of %s: %v", hash, err), err)
	}
	return sql.NullInt64{Int64: marker.DeletionRevision, Valid: true}, nil
}

func (r *mediaRestore) insert(ctx context.Context, asset *commodorepb.ExpiredMedia, previous previousMediaIdentity, playbackID string, revision sql.NullInt64) error {
	id, hash, createdAt := uuid.NewString(), asset.GetArtifactHash(), asset.GetCreatedAt().AsTime()
	var inserted int64
	var err error
	missing := "the stream it was recorded from no longer exists"
	switch asset.GetArtifactType() {
	case "dvr":
		inserted, err = r.q.RestoreDVRRegistration(ctx, commodoredb.RestoreDVRRegistrationParams{
			ID: id, TenantID: r.tenantID, UserID: previous.userID, ArtifactHash: hash, InternalName: previous.internalName, PlaybackID: playbackID,
			StreamInternalName: asset.GetStreamInternalName(), OriginClusterID: r.cluster, StorageClusterID: asset.GetStorageClusterId(),
			DurationMs: asset.GetDurationMs(), RetentionUntil: r.decision.until, RetentionChoiceDays: r.decision.choiceDays, Restrict: previous.restrict,
			CatalogRevision: revision, SupersedesID: previous.artifactID, CreatedAt: createdAt,
		})
	case "clip":
		inserted, err = r.q.RestoreClipRegistration(ctx, commodoredb.RestoreClipRegistrationParams{
			ID: id, TenantID: r.tenantID, UserID: previous.userID, ArtifactHash: hash, InternalName: previous.internalName, PlaybackID: playbackID,
			Title: orDefault(asset.GetTitle(), "Clip"), Description: asset.GetDescription(), StartMs: asset.GetStartMs(), DurationMs: asset.GetDurationMs(),
			StreamInternalName: asset.GetStreamInternalName(), OriginClusterID: r.cluster, StorageClusterID: asset.GetStorageClusterId(),
			RetentionUntil: r.decision.until, RetentionChoiceDays: r.decision.choiceDays, Restrict: previous.restrict,
			CatalogRevision: revision, SupersedesID: previous.artifactID, CreatedAt: createdAt,
		})
	case "vod":
		filename := orDefault(asset.GetFilename(), hash)
		inserted, err = r.q.RestoreVODRegistration(ctx, commodoredb.RestoreVODRegistrationParams{
			ID: id, TenantID: r.tenantID, UserID: previous.userID, ArtifactHash: hash, InternalName: previous.internalName, PlaybackID: playbackID,
			Title: orDefault(asset.GetTitle(), filename), Description: asset.GetDescription(), Filename: filename, ContentType: asset.GetContentType(),
			OriginClusterID: r.cluster, StorageClusterID: asset.GetStorageClusterId(),
			RetentionUntil: r.decision.until, RetentionChoiceDays: r.decision.choiceDays, Restrict: previous.restrict,
			CatalogRevision: revision, SupersedesID: previous.artifactID, CreatedAt: createdAt,
		})
	case "chapter":
		missing = "its recording is not registered"
		inserted, err = r.insertChapter(ctx, asset, previous, id, playbackID, revision)
	}
	if err != nil {
		if status.Code(err) != codes.Unknown {
			return err
		}
		return txStatus(status.Errorf(codes.Internal, "register %s again: %v", hash, err), err)
	}
	if inserted != 1 {
		return status.Errorf(codes.FailedPrecondition, "%s %s cannot be registered again: %s", asset.GetArtifactType(), hash, missing)
	}
	return nil
}

// insertChapter registers a chapter as its finalization did, with the access of
// its recording.
func (r *mediaRestore) insertChapter(ctx context.Context, asset *commodorepb.ExpiredMedia, previous previousMediaIdentity, id, playbackID string, revision sql.NullInt64) (int64, error) {
	chapterID, hash := asset.GetChapterId(), asset.GetArtifactHash()
	if chapterID == "" || asset.GetRecordingHash() == "" {
		return 0, status.Error(codes.InvalidArgument, "a chapter needs its chapter_id and recording_hash")
	}
	stored, err := r.q.UpsertChapterPlaybackID(ctx, commodoredb.UpsertChapterPlaybackIDParams{
		ChapterID: chapterID, TenantID: r.tenantID, PlaybackID: playbackID, ArtifactHash: hash, DvrHash: asset.GetRecordingHash(),
	})
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(stored, playbackID) {
		return 0, status.Errorf(codes.FailedPrecondition, "chapter %s already has playback ID %s", chapterID, stored)
	}
	if err = lockChapterParents(ctx, r.tx, r.tenantID, asset.GetRecordingHash()); err != nil {
		return 0, err
	}
	inserted, err := r.q.UpsertChapterVODAsset(ctx, commodoredb.UpsertChapterVODAssetParams{
		ID: id, TenantID: r.tenantID, DvrHash: asset.GetRecordingHash(), VodHash: hash, InternalName: previous.internalName, PlaybackID: stored,
		Title: sql.NullString{String: "DVR chapter", Valid: true}, Filename: "dvr-chapter-" + chapterID + ".mkv",
		ContentType:     sql.NullString{String: "video/x-matroska", Valid: true},
		OriginClusterID: r.cluster, StorageClusterID: asset.GetStorageClusterId(), OriginID: sql.NullString{String: chapterID, Valid: true},
	})
	if err != nil || inserted != 1 {
		return inserted, err
	}
	return r.q.MarkRestoredChapter(ctx, commodoredb.MarkRestoredChapterParams{
		RetentionUntil: r.decision.until, CatalogRevision: revision, SupersedesID: previous.artifactID,
		CreatedAt: asset.GetCreatedAt().AsTime(), TenantID: r.tenantID, ArtifactHash: hash,
	})
}

func orDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
