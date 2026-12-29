package grpc

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/customeraddress"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// activeSigningKeyCap matches Studio's per-project limit of 10 active keys.
const activeSigningKeyCap = 10

// CreateSigningKey generates a new ES256 keypair, stores the public key, and
// returns the private PEM exactly once. The private key is never persisted.
func (s *CommodoreServer) CreateSigningKey(ctx context.Context, req *commodorepb.CreateSigningKeyRequest) (*commodorepb.CreateSigningKeyResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}

	privatePEM, publicPEM, kid, err := auth.GenerateES256Keypair()
	if err != nil {
		s.logger.WithError(err).Error("ES256 keypair generation failed")
		return nil, status.Errorf(codes.Internal, "key generation failed")
	}

	var created commodoredb.CreateSigningKeyRow
	txErr := s.withStatusTx(ctx,
		func(err error) error {
			s.logger.WithError(err).Error("begin signing-key tx failed")
			return status.Errorf(codes.Internal, "database error")
		},
		func(err error) error {
			s.logger.WithError(err).Error("commit signing-key tx failed")
			return status.Errorf(codes.Internal, "database error")
		},
		func(tx *sql.Tx) error {
			// Serialize concurrent CreateSigningKey for this tenant so the cap check
			// and INSERT are atomic. Released on commit/rollback.
			queries := commodoredb.New(tx)
			if lockErr := queries.LockSigningKeyTenant(ctx, tenantID); lockErr != nil {
				s.logger.WithError(lockErr).Error("advisory lock for signing-key create failed")
				return txStatus(status.Errorf(codes.Internal, "database error"), lockErr)
			}

			activeCount, cntErr := queries.CountActiveSigningKeys(ctx, tenantID)
			if cntErr != nil {
				s.logger.WithError(cntErr).Error("count active signing keys failed")
				return txStatus(status.Errorf(codes.Internal, "database error"), cntErr)
			}
			if activeCount >= activeSigningKeyCap {
				return status.Errorf(codes.ResourceExhausted, "tenant has reached the active signing-key cap (%d); revoke an existing key first", activeSigningKeyCap)
			}

			var insErr error
			created, insErr = queries.CreateSigningKey(ctx, commodoredb.CreateSigningKeyParams{
				TenantID:     tenantID,
				Kid:          kid,
				Name:         name,
				PublicKeyPem: publicPEM,
			})
			if insErr != nil {
				s.logger.WithError(insErr).Error("insert signing key failed")
				return txStatus(status.Errorf(codes.Internal, "database error"), insErr)
			}
			if !created.CreatedAt.Valid {
				s.logger.Error("insert signing key returned NULL created_at")
				return status.Errorf(codes.Internal, "database error")
			}

			if auditErr := s.writeSigningKeyAudit(ctx, tx, tenantID, kid, "create", userID, name); auditErr != nil {
				return txStatus(status.Errorf(codes.Internal, "database error"), auditErr)
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	return &commodorepb.CreateSigningKeyResponse{
		SigningKey: &commodorepb.SigningKey{
			Id:           created.ID,
			Kid:          kid,
			Name:         name,
			Algorithm:    "ES256",
			PublicKeyPem: publicPEM,
			Status:       "active",
			CreatedAt:    created.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		},
		PrivateKeyPem: privatePEM,
	}, nil
}

// GetSigningKey fetches a single signing key, tenant-scoped.
func (s *CommodoreServer) GetSigningKey(ctx context.Context, req *commodorepb.GetSigningKeyRequest) (*commodorepb.SigningKey, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetId())
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	if !globalid.IsUUID(id) {
		return nil, status.Error(codes.NotFound, "signing key not found")
	}
	row, err := commodoredb.New(s.db).GetSigningKey(ctx, commodoredb.GetSigningKeyParams{ID: id, TenantID: tenantID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "signing key not found")
	}
	if err != nil {
		s.logger.WithError(err).Error("get signing key failed")
		return nil, status.Errorf(codes.Internal, "database error")
	}
	return signingKeyProto(row.ID, row.Kid, row.Name, row.Algorithm, row.PublicKeyPem, row.Status, row.CreatedAt, row.LastUsedAt, row.RevokedAt)
}

// ListSigningKeys returns the tenant's signing keys with optional status filter.
func (s *CommodoreServer) ListSigningKeys(ctx context.Context, req *commodorepb.ListSigningKeysRequest) (*commodorepb.ListSigningKeysResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	queries := commodoredb.New(s.db)
	statusFilter := strings.ToLower(strings.TrimSpace(req.GetStatusFilter()))
	if statusFilter != "active" && statusFilter != "revoked" {
		statusFilter = ""
	}
	var afterCreatedAt time.Time
	if afterID := strings.TrimSpace(req.GetAfterId()); afterID != "" {
		if !globalid.IsUUID(afterID) {
			return nil, status.Error(codes.InvalidArgument, "after cursor not found")
		}
		cursor, cursorErr := queries.GetSigningKeyCursor(ctx, commodoredb.GetSigningKeyCursorParams{ID: afterID, TenantID: tenantID})
		if cursorErr != nil {
			if errors.Is(cursorErr, sql.ErrNoRows) {
				return nil, status.Error(codes.InvalidArgument, "after cursor not found")
			}
			s.logger.WithError(cursorErr).Error("lookup signing key cursor failed")
			return nil, status.Errorf(codes.Internal, "database error")
		}
		if !cursor.Valid {
			s.logger.Error("signing key cursor returned NULL created_at")
			return nil, status.Errorf(codes.Internal, "database error")
		}
		afterCreatedAt = cursor.Time
	}

	out, err := listSigningKeysFromCatalog(ctx, queries, tenantID, statusFilter, strings.TrimSpace(req.GetAfterId()), afterCreatedAt, int32(limit+1))
	if err != nil {
		s.logger.WithError(err).Error("list signing keys failed")
		return nil, status.Errorf(codes.Internal, "database error")
	}

	resp := &commodorepb.ListSigningKeysResponse{}
	if len(out) > limit {
		resp.NextAfterId = out[limit-1].Id
		out = out[:limit]
	}
	resp.SigningKeys = out
	return resp, nil
}

// RevokeSigningKey marks the key revoked and persists a durable invalidation
// outbox row in the same transaction so the mutation cannot succeed without a
// retry record. After commit, attempts a synchronous fanout; partial failure
// leaves the row pending for the worker to replay.
func (s *CommodoreServer) RevokeSigningKey(ctx context.Context, req *commodorepb.RevokeSigningKeyRequest) (*commodorepb.SigningKey, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetId())
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	if !globalid.IsUUID(id) {
		return nil, status.Error(codes.NotFound, "signing key not found or already revoked")
	}

	sk, err := s.revokeSigningKey(ctx, id, tenantID, userID, nil)
	if errors.Is(err, errSigningKeyNotActive) {
		return nil, status.Error(codes.NotFound, "signing key not found or already revoked")
	}
	return sk, err
}

// errSigningKeyNotActive reports a key that does not exist or was revoked before.
var errSigningKeyNotActive = errors.New("signing key is not active")

// revokeSigningKey revokes an active key for actorID. record, when set, writes
// further rows in the revoking transaction.
func (s *CommodoreServer) revokeSigningKey(ctx context.Context, id, tenantID, actorID string, record func(*sql.Tx) error) (*commodorepb.SigningKey, error) {
	var (
		sk       *commodorepb.SigningKey
		outboxID string
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error {
			s.logger.WithError(err).Error("begin revoke signing-key tx failed")
			return status.Errorf(codes.Internal, "database error")
		},
		func(err error) error {
			s.logger.WithError(err).Error("commit revoke signing-key tx failed")
			return status.Errorf(codes.Internal, "database error")
		},
		func(tx *sql.Tx) error {
			revoked, revokeErr := commodoredb.New(tx).RevokeSigningKey(ctx, commodoredb.RevokeSigningKeyParams{ID: id, TenantID: tenantID})
			if errors.Is(revokeErr, sql.ErrNoRows) {
				return errSigningKeyNotActive
			}
			if revokeErr != nil {
				s.logger.WithError(revokeErr).Error("revoke signing key failed")
				return txStatus(status.Errorf(codes.Internal, "database error"), revokeErr)
			}
			var decodeErr error
			sk, decodeErr = signingKeyProto(revoked.ID, revoked.Kid, revoked.Name, revoked.Algorithm, revoked.PublicKeyPem, revoked.Status, revoked.CreatedAt, revoked.LastUsedAt, revoked.RevokedAt)
			if decodeErr != nil {
				s.logger.WithError(decodeErr).Error("decode revoked signing key failed")
				return status.Errorf(codes.Internal, "database error")
			}

			// Empty internal_names = scope-all; Foghorn fans out across every protected
			// stream the tenant currently owns. Snapshotting the list here would miss
			// streams added between revoke and worker run, so we let Foghorn re-resolve.
			var enqueueErr error
			outboxID, enqueueErr = s.enqueueInvalidationOutbox(ctx, tx, tenantID, "key_revoked", nil)
			if enqueueErr != nil {
				s.logger.WithError(enqueueErr).Error("enqueue invalidation outbox failed; aborting revoke")
				return txStatus(status.Errorf(codes.Internal, "database error"), enqueueErr)
			}

			if auditErr := s.writeSigningKeyAudit(ctx, tx, tenantID, sk.GetKid(), "revoke", actorID, sk.GetName()); auditErr != nil {
				return txStatus(status.Errorf(codes.Internal, "database error"), auditErr)
			}
			if record != nil {
				if recordErr := record(tx); recordErr != nil {
					return txStatus(status.Errorf(codes.Internal, "database error"), recordErr)
				}
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	s.tryDispatchInvalidationOutbox(ctx, outboxID, tenantID, "key_revoked", nil)

	return sk, nil
}

func (s *CommodoreServer) RecordSigningKeyUse(ctx context.Context, req *commodorepb.RecordSigningKeyUseRequest) (*emptypb.Empty, error) {
	tenantID := strings.TrimSpace(req.GetTenantId())
	kid := strings.TrimSpace(req.GetKid())
	if tenantID == "" || kid == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and kid are required")
	}
	if err := commodoredb.New(s.db).RecordSigningKeyUse(ctx, commodoredb.RecordSigningKeyUseParams{TenantID: tenantID, Kid: kid}); err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id": tenantID,
			"kid":       kid,
		}).Warn("record signing key use failed")
		return nil, status.Errorf(codes.Internal, "database error")
	}
	return &emptypb.Empty{}, nil
}

// SetPlaybackPolicy persists a per-object playback policy and triggers the
// cache-invalidate + invalidate_sessions fanout. Validates exactly one of
// stream_id / vod_asset_id / clip_id / dvr_recording_id. A stream change
// reaches its running recordings and their chapters; apply_to_existing_media
// also reaches its ended recordings, their chapters and its clips. A recording
// change reaches the recording and its chapters in any state but deleted.
func (s *CommodoreServer) SetPlaybackPolicy(ctx context.Context, req *commodorepb.SetPlaybackPolicyRequest) (*commodorepb.SetPlaybackPolicyResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	target, err := pickPolicyTarget(req)
	if err != nil {
		return nil, err
	}
	applyToExisting := req.GetApplyToExistingMedia()
	if applyToExisting && target.kind != "stream" {
		return nil, status.Error(codes.InvalidArgument, "apply_to_existing_media requires stream_id")
	}
	policyType := strings.ToLower(strings.TrimSpace(req.GetType()))
	switch policyType {
	case "public", "jwt", "webhook":
	default:
		return nil, status.Error(codes.InvalidArgument, `type must be "public", "jwt", or "webhook"`)
	}

	// Build the JSONB blob (no plaintext secret in the JSON — it goes in the
	// separate fieldcrypt-encrypted column).
	policyJSON, err := buildPolicyJSON(policyType, req)
	if err != nil {
		return nil, err
	}
	if policyType == "jwt" {
		if keyErr := s.validateJWTPolicyKeys(ctx, tenantID, req.GetJwt().GetAllowedKids()); keyErr != nil {
			return nil, keyErr
		}
	}
	// The URL check resolves DNS, so it runs before a transaction is open.
	if policyType == "webhook" {
		if _, admitErr := s.admitCustomerAddress(ctx, tenantID, customeraddress.PlaybackWebhook, req.GetWebhook().GetUrl()); admitErr != nil {
			return nil, admitErr
		}
	}

	requiresAuth := policyType != "public"
	// Request-only work runs once, before the transaction, so a replay repeats no DNS lookup or encryption.
	var (
		newWebhookSecretEnc sql.NullString
		reuseWebhookSecret  bool
	)
	if policyType == "webhook" {
		wh := req.GetWebhook()
		if wh == nil {
			return nil, status.Error(codes.InvalidArgument, "webhook policy requires webhook block")
		}
		if secret := strings.TrimSpace(wh.GetSecretPt()); secret == "" {
			reuseWebhookSecret = true
		} else {
			enc, encErr := s.playbackWebhookEncryptor.Encrypt(secret)
			if encErr != nil {
				s.logger.WithError(encErr).Error("encrypt webhook secret failed")
				return nil, status.Errorf(codes.Internal, "secret encryption failed")
			}
			newWebhookSecretEnc = sql.NullString{String: enc, Valid: true}
		}
	}
	// Snapshot the changed object's internal_name so the worker can replay an invalidation for exactly the affected
	// stream/asset/clip. The name does not depend on the policy being written. A recording's name is read in the
	// transaction instead, because scopeInternalNames answers a failed lookup with the whole tenant.
	var scopedNames []string
	if target.kind != "dvr" {
		scopedNames = s.scopeInternalNames(ctx, tenantID, protectedScopeForTarget(target))
	}
	var (
		responseID string
		outboxID   string
		counts     playbackPolicyCounts
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error {
			s.logger.WithError(err).Error("begin set-policy tx failed")
			return status.Errorf(codes.Internal, "database error")
		},
		func(err error) error {
			s.logger.WithError(err).Error("commit set-policy tx failed")
			return status.Errorf(codes.Internal, "database error")
		},
		func(tx *sql.Tx) error {
			webhookSecretEnc := newWebhookSecretEnc
			if reuseWebhookSecret {
				existing, lookupErr := lookupExistingWebhookSecret(ctx, tx, target, tenantID)
				if lookupErr != nil {
					return lookupErr
				}
				webhookSecretEnc = existing
			}

			queries := commodoredb.New(tx)
			var (
				err               error
				objectID          string
				recordingStreamID string
			)
			switch target.kind {
			case "stream":
				if !globalid.IsUUID(target.id) {
					return status.Errorf(codes.NotFound, "%s not found", target.kind)
				}
				responseID, counts, err = changeStreamPlaybackPolicy(ctx, tx, tenantID, target.id,
					playbackPolicyValue{requiresAuth, string(policyJSON), webhookSecretEnc}, applyToExisting)
				objectID = responseID
			case "dvr":
				var updated commodoredb.SetRecordingPlaybackPolicyRow
				updated, _, err = changeRecordingPlaybackPolicy(ctx, tx, tenantID, target.id,
					playbackPolicyValue{requiresAuth, string(policyJSON), webhookSecretEnc})
				responseID, objectID = updated.DvrHash, updated.ID
				if err == nil {
					var scopeErr error
					if scopedNames, recordingStreamID, scopeErr = recordingScope(ctx, queries, tenantID, objectID); scopeErr != nil {
						s.logger.WithError(scopeErr).Error("read recording invalidation scope failed; aborting policy change")
						return txStatus(status.Error(codes.Internal, "database error"), scopeErr)
					}
				}
			case "vod_asset":
				var updated commodoredb.SetVODPlaybackPolicyRow
				updated, err = queries.SetVODPlaybackPolicy(ctx, commodoredb.SetVODPlaybackPolicyParams{
					RequiresAuth: requiresAuth, PlaybackPolicy: string(policyJSON), WebhookSecret: webhookSecretEnc,
					TargetID: target.id, TenantID: tenantID,
				})
				responseID, objectID = updated.VodHash, updated.ID
			case "clip":
				var updated commodoredb.SetClipPlaybackPolicyRow
				updated, err = queries.SetClipPlaybackPolicy(ctx, commodoredb.SetClipPlaybackPolicyParams{
					RequiresAuth: requiresAuth, PlaybackPolicy: string(policyJSON), WebhookSecret: webhookSecretEnc,
					TargetID: target.id, TenantID: tenantID,
				})
				responseID, objectID = updated.ClipHash, updated.ID
			}
			if errors.Is(err, sql.ErrNoRows) {
				if target.kind == "vod_asset" {
					isChapter, chapterErr := queries.IsDVRChapterPlaybackTarget(ctx, commodoredb.IsDVRChapterPlaybackTargetParams{
						TargetID: target.id, TenantID: tenantID,
					})
					if chapterErr != nil {
						s.logger.WithError(chapterErr).Error("classify DVR chapter playback target failed")
						return txStatus(status.Error(codes.Internal, "database error"), chapterErr)
					}
					if isChapter {
						return chapterTargetError(ctx, queries, tenantID, target.id)
					}
				}
				return status.Errorf(codes.NotFound, "%s not found", targetNoun(target.kind))
			}
			if err != nil {
				s.logger.WithFields(logging.Fields{
					"target": target.kind,
					"error":  err,
				}).Error("update playback policy failed")
				return txStatus(status.Errorf(codes.Internal, "database error"), err)
			}

			var enqueueErr error
			outboxID, enqueueErr = s.enqueueInvalidationOutbox(ctx, tx, tenantID, "policy_change", scopedNames)
			if enqueueErr != nil {
				s.logger.WithError(enqueueErr).Error("enqueue invalidation outbox failed; aborting policy change")
				return txStatus(status.Errorf(codes.Internal, "database error"), enqueueErr)
			}
			// Playback policy belongs to the changed object's authority and, for a
			// stream, to those of its recordings, chapters and clips; no other
			// object of the tenant carries it. The refreshes are queued atomically
			// with the policy mutation.
			if refreshErr := enqueuePlaybackPolicyRefreshes(ctx, queries, tenantID, target.kind, objectID, "playback-policy:"+outboxID); refreshErr != nil {
				s.logger.WithError(refreshErr).Error("enqueue media authority refresh failed; aborting policy change")
				return txStatus(status.Errorf(codes.Internal, "database error"), refreshErr)
			}
			var eventErr error
			switch target.kind {
			case "stream":
				eventErr = s.enqueueStreamUpdatedTx(ctx, tx, tenantID, userID, responseID, []string{"playback_policy"})
				if eventErr == nil && applyToExisting {
					// The audit summary has no domain event, so it reaches neither
					// webhooks nor the public event stream.
					eventErr = s.enqueueEventTx(ctx, tx, s.buildStreamPolicyAppliedEvent(tenantID, userID, responseID, counts), nil)
				}
			case "dvr":
				eventErr = s.enqueueEventTx(ctx, tx, s.buildArtifactEvent(eventPlaybackPolicyChanged, tenantID, userID, ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR, responseID, recordingStreamID, policyType, nil), nil)
			case "vod_asset":
				eventErr = s.enqueueEventTx(ctx, tx, s.buildArtifactEvent(eventPlaybackPolicyChanged, tenantID, userID, ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, responseID, "", policyType, nil), nil)
			case "clip":
				eventErr = s.enqueueEventTx(ctx, tx, s.buildArtifactEvent(eventPlaybackPolicyChanged, tenantID, userID, ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP, responseID, "", policyType, nil), nil)
			}
			if eventErr != nil {
				s.logger.WithError(eventErr).Error("enqueue playback policy event failed; aborting policy change")
				return txStatus(status.Errorf(codes.Internal, "database error"), eventErr)
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	s.tryDispatchInvalidationOutbox(ctx, outboxID, tenantID, "policy_change", scopedNames)

	resp := &commodorepb.SetPlaybackPolicyResponse{RequiresAuth: requiresAuth}
	switch target.kind {
	case "stream":
		resp.StreamId = responseID
	case "vod_asset":
		resp.VodAssetId = responseID
	case "clip":
		resp.ClipId = responseID
	case "dvr":
		resp.DvrRecordingId = responseID
	}
	return resp, nil
}

// buildStreamPolicyAppliedEvent is the audit summary of a stream change made
// with apply_to_existing_media. Counts are rows written, including rows that
// already had the policy.
func (s *CommodoreServer) buildStreamPolicyAppliedEvent(tenantID, userID, streamID string, counts playbackPolicyCounts) *ipcpb.ServiceEvent {
	event := s.buildStreamChangeEvent(eventStreamPlaybackPolicyAppliedToExisting, tenantID, userID, streamID, []string{"playback_policy"})
	change := event.GetStreamChangeEvent()
	change.RecordingsUpdated = countField(counts.Recordings)
	change.ChaptersUpdated = countField(counts.Chapters)
	change.ClipsUpdated = countField(counts.Clips)
	return event
}

func countField(n int64) *uint32 {
	v := uint32(min(max(n, 0), math.MaxUint32))
	return &v
}

// recordingScope returns the session name to invalidate for a recording, and
// the recording's stream. A recording without an internal name is an error,
// never an empty list, which would invalidate the whole tenant.
func recordingScope(ctx context.Context, queries *commodoredb.Queries, tenantID, recordingID string) ([]string, string, error) {
	recording, err := queries.GetDVRRecordingForTenant(ctx, commodoredb.GetDVRRecordingForTenantParams{TenantID: tenantID, RecordingID: recordingID})
	if err != nil {
		return nil, "", err
	}
	name := strings.TrimSpace(recording.InternalName)
	if name == "" {
		return nil, "", fmt.Errorf("recording %s has no internal name", recordingID)
	}
	if !strings.HasPrefix(name, "dvr+") {
		name = "dvr+" + name
	}
	return []string{name}, recording.StreamID, nil
}

// chapterTargetError rejects a chapter target and names the recording whose
// policy the chapter follows.
func chapterTargetError(ctx context.Context, queries *commodoredb.Queries, tenantID, target string) error {
	const msg = "artifact is a DVR chapter; its playback policy follows its recording"
	chapter, err := queries.ResolveVODTenantArtifact(ctx, commodoredb.ResolveVODTenantArtifactParams{Identifier: target, TenantID: tenantID})
	if err != nil {
		return txStatus(status.Error(codes.Internal, "database error"), err)
	}
	parents, err := queries.ListChapterParentRecordings(ctx, commodoredb.ListChapterParentRecordingsParams{
		TenantID: tenantID, ArtifactHashes: []string{chapter.VodHash},
	})
	if err != nil {
		return txStatus(status.Error(codes.Internal, "database error"), err)
	}
	if len(parents) == 0 {
		return status.Error(codes.FailedPrecondition, msg+", which no longer exists")
	}
	recording, err := queries.GetDVRRecordingForTenant(ctx, commodoredb.GetDVRRecordingForTenantParams{
		TenantID: tenantID, RecordingID: parents[0].RecordingID,
	})
	if err != nil {
		return txStatus(status.Error(codes.Internal, "database error"), err)
	}
	return status.Errorf(codes.FailedPrecondition, "%s; set it on recording %s (dvr_recording_id)", msg, recording.DvrHash)
}

func targetNoun(kind string) string {
	if kind == "dvr" {
		return "dvr_recording"
	}
	return kind
}

// ResolvePlaybackPolicy returns policy data for public reads and enforcement.
// Webhook secrets are decrypted only when include_webhook_secret is set.
//
// Caller provides exactly one of playback_id or internal_name:
//   - GraphQL field resolvers have playback_id (public identifier).
//   - Foghorn USER_NEW handler has the MistServer internal_name only.
func (s *CommodoreServer) ResolvePlaybackPolicy(ctx context.Context, req *commodorepb.ResolvePlaybackPolicyRequest) (*commodorepb.ResolvePlaybackPolicyResponse, error) {
	serviceCall := middleware.IsServiceCall(ctx)
	if req.GetIncludeWebhookSecret() && !serviceCall {
		return nil, status.Error(codes.PermissionDenied, "webhook policy secrets require service authentication")
	}
	playbackID := strings.TrimSpace(req.GetPlaybackId())
	internalName := strings.TrimSpace(req.GetInternalName())
	if (playbackID == "") == (internalName == "") {
		return nil, status.Error(codes.InvalidArgument, "exactly one of playback_id or internal_name is required")
	}

	var (
		policyJSON []byte
		secretEnc  sql.NullString
		tenantID   string
		err        error
	)
	if playbackID != "" {
		policyJSON, secretEnc, tenantID, err = s.lookupPolicyByPlaybackID(ctx, playbackID)
	} else {
		policyJSON, secretEnc, tenantID, err = s.lookupPolicyByInternalName(ctx, internalName)
	}
	blocked := errors.Is(err, errStreamOperatorBlocked)
	if err != nil && !blocked {
		return nil, err
	}
	if !serviceCall {
		callerTenantID := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
		if callerTenantID == "" {
			return nil, status.Error(codes.Unauthenticated, "playback policy requires tenant authentication")
		}
		if callerTenantID != tenantID {
			return nil, status.Error(codes.NotFound, "playback policy not found")
		}
	}
	if blocked {
		return nil, status.Error(codes.PermissionDenied, "this stream is blocked by the platform operator")
	}

	resp := &commodorepb.ResolvePlaybackPolicyResponse{TenantId: tenantID}
	if len(policyJSON) == 0 {
		resp.Type = "public"
		return resp, nil
	}

	var parsed policyDoc
	if err := json.Unmarshal(policyJSON, &parsed); err != nil {
		s.logger.WithError(err).WithField("playback_id", playbackID).Error("decode playback policy failed")
		return nil, status.Errorf(codes.Internal, "policy decode error")
	}
	resp.Type = parsed.Type
	resp.AllowedOrigins = parsed.AllowedOrigins

	switch parsed.Type {
	case "jwt":
		jwtPolicy := &commodorepb.PlaybackJwtPolicy{}
		if parsed.JWT != nil {
			jwtPolicy.AllowedKids = parsed.JWT.AllowedKids
			jwtPolicy.RequiredAudience = parsed.JWT.RequiredAudience
			jwtPolicy.RequiredClaimsJson = parsed.JWT.RequiredClaimsJSON
		}
		keys, err := s.fetchActiveSigningKeys(ctx, tenantID)
		if err != nil {
			s.logger.WithError(err).Error("fetch active signing keys failed")
			return nil, status.Errorf(codes.Internal, "keyset fetch error")
		}
		jwtPolicy.ActiveKeys = keys
		resp.JwtPolicy = jwtPolicy
	case "webhook":
		if parsed.Webhook == nil {
			s.logger.WithField("playback_id", playbackID).Error("webhook policy missing webhook block")
			return nil, status.Errorf(codes.Internal, "policy state inconsistent")
		}
		secret := ""
		if req.GetIncludeWebhookSecret() {
			if !secretEnc.Valid {
				s.logger.WithField("playback_id", playbackID).Error("webhook policy missing encrypted secret")
				return nil, status.Errorf(codes.Internal, "policy state inconsistent")
			}
			decrypted, err := s.playbackWebhookEncryptor.Decrypt(secretEnc.String)
			if err != nil {
				s.observeFieldDecryptFailure("playback_webhook_secret", secretEnc.String)
				s.logger.WithError(err).Error("decrypt webhook secret failed")
				return nil, status.Errorf(codes.Internal, "secret decrypt error")
			}
			secret = decrypted
		}
		resp.WebhookPolicy = &commodorepb.PlaybackWebhookPolicy{
			Url:         parsed.Webhook.URL,
			TimeoutMs:   int32(parsed.Webhook.TimeoutMs),
			SecretPt:    secret,
			ContextJson: string(parsed.Webhook.Context),
		}
	case "public":
		// fall through; nothing else to populate
	default:
		s.logger.WithField("type", parsed.Type).WithField("playback_id", playbackID).Error("unknown playback policy type")
		return nil, status.Errorf(codes.Internal, "unknown policy type")
	}

	return resp, nil
}

// ----------------------------------------------------------------------------
// helpers
// ----------------------------------------------------------------------------

type policyTarget struct {
	kind string // "stream" | "vod_asset" | "clip" | "dvr"
	id   string
}

func lookupExistingWebhookSecret(ctx context.Context, tx *sql.Tx, target policyTarget, tenantID string) (sql.NullString, error) {
	queries := commodoredb.New(tx)
	var existing sql.NullString
	var err error
	switch target.kind {
	case "stream":
		existing, err = queries.GetStreamWebhookSecret(ctx, commodoredb.GetStreamWebhookSecretParams{TargetID: target.id, TenantID: tenantID})
	case "vod_asset":
		existing, err = queries.GetVODWebhookSecret(ctx, commodoredb.GetVODWebhookSecretParams{TargetID: target.id, TenantID: tenantID})
	case "clip":
		existing, err = queries.GetClipWebhookSecret(ctx, commodoredb.GetClipWebhookSecretParams{TargetID: target.id, TenantID: tenantID})
	case "dvr":
		existing, err = lookupRecordingWebhookSecret(ctx, queries, target.id, tenantID)
	default:
		err = sql.ErrNoRows
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return existing, status.Errorf(codes.NotFound, "%s not found", targetNoun(target.kind))
		}
		return existing, txStatus(status.Error(codes.Internal, "database error"), err)
	}
	if !existing.Valid || strings.TrimSpace(existing.String) == "" {
		return existing, status.Error(codes.InvalidArgument, "webhook policy requires a non-empty secret")
	}
	return existing, nil
}

// lookupRecordingWebhookSecret returns the secret a recording's playback is
// checked with: its own, or its stream's while it has no policy of its own.
func lookupRecordingWebhookSecret(ctx context.Context, queries *commodoredb.Queries, target, tenantID string) (sql.NullString, error) {
	recording, err := queries.GetDVRRecordingForTenant(ctx, commodoredb.GetDVRRecordingForTenantParams{TenantID: tenantID, RecordingID: target})
	if err != nil {
		return sql.NullString{}, err
	}
	source, err := queries.GetArtifactMediaAuthoritySource(ctx, recording.ID)
	if err != nil {
		return sql.NullString{}, err
	}
	if source.TenantID != tenantID || source.ArtifactKind != "dvr" {
		return sql.NullString{}, sql.ErrNoRows
	}
	return sql.NullString{String: source.PlaybackWebhookSecretEnc, Valid: source.PlaybackWebhookSecretEnc != ""}, nil
}

func pickPolicyTarget(req *commodorepb.SetPlaybackPolicyRequest) (policyTarget, error) {
	count := 0
	var t policyTarget
	if id := strings.TrimSpace(req.GetStreamId()); id != "" {
		t = policyTarget{kind: "stream", id: id}
		count++
	}
	if id := strings.TrimSpace(req.GetVodAssetId()); id != "" {
		t = policyTarget{kind: "vod_asset", id: id}
		count++
	}
	if id := strings.TrimSpace(req.GetClipId()); id != "" {
		t = policyTarget{kind: "clip", id: id}
		count++
	}
	if id := strings.TrimSpace(req.GetDvrRecordingId()); id != "" {
		t = policyTarget{kind: "dvr", id: id}
		count++
	}
	if count == 0 {
		return t, status.Error(codes.InvalidArgument, "exactly one of stream_id, vod_asset_id, clip_id, dvr_recording_id is required")
	}
	if count > 1 {
		return t, status.Error(codes.InvalidArgument, "only one of stream_id, vod_asset_id, clip_id, dvr_recording_id may be set")
	}
	return t, nil
}

// policyDoc is the on-disk shape of playback_policy JSONB.
//
// Pointer types on JWT/Webhook so encoding/json's `omitempty` actually
// omits them — struct-value omitempty in Go only triggers on the zero
// value of the type, which for nested structs almost never matches.
type policyDoc struct {
	Type    string              `json:"type"`
	JWT     *policyJWTSection   `json:"jwt,omitempty"`
	Webhook *policyWebhookField `json:"webhook,omitempty"`
	// AllowedOrigins holds normalized origins (auth.NormalizeAllowedOrigins)
	// admitted to play a jwt or webhook policy's content.
	AllowedOrigins []string `json:"allowed_origins,omitempty"`
}

type policyJWTSection struct {
	AllowedKids        []string          `json:"allowed_kids,omitempty"`
	RequiredAudience   []string          `json:"required_audience,omitempty"`
	RequiredClaimsJSON map[string]string `json:"required_claims_json,omitempty"`
}

type policyWebhookField struct {
	URL       string `json:"url"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
	// Context is the tenant's JSON object, forwarded verbatim in every gate request.
	Context json.RawMessage `json:"context,omitempty"`
}

// maxWebhookContextBytes bounds the compacted webhook context, which rides
// every gate request and every sealed media authority of the object.
const maxWebhookContextBytes = 4096

// webhookContextJSON validates a webhook policy's context: empty, or a JSON
// object of at most maxWebhookContextBytes once compacted.
func webhookContextJSON(raw string) (json.RawMessage, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &object); err != nil || object == nil {
		return nil, status.Error(codes.InvalidArgument, "webhook context must be a JSON object")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return nil, status.Error(codes.InvalidArgument, "webhook context must be a JSON object")
	}
	if compact.Len() > maxWebhookContextBytes {
		return nil, status.Errorf(codes.InvalidArgument, "webhook context must be at most %d bytes", maxWebhookContextBytes)
	}
	return json.RawMessage(compact.Bytes()), nil
}

func buildPolicyJSON(policyType string, req *commodorepb.SetPlaybackPolicyRequest) ([]byte, error) {
	doc := policyDoc{Type: policyType}
	if len(req.GetAllowedOrigins()) > 0 {
		// Public content has no playback check for an origin rule to join.
		if policyType == "public" {
			return nil, status.Error(codes.InvalidArgument, "allowed origins require a jwt or webhook policy")
		}
		origins, err := auth.NormalizeAllowedOrigins(req.GetAllowedOrigins())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid allowed origins: %v", err)
		}
		doc.AllowedOrigins = origins
	}
	switch policyType {
	case "public":
		// nothing else
	case "jwt":
		j := req.GetJwt()
		// Always emit a jwt block for jwt policies (even if empty) so
		// downstream readers can rely on its presence as a type marker.
		section := &policyJWTSection{}
		if j != nil {
			if hasBlankKid(j.GetAllowedKids()) {
				return nil, status.Error(codes.InvalidArgument, "allowed kids must not be blank; omit allowedKids to accept any active signing key")
			}
			section.AllowedKids = sortedUnique(j.GetAllowedKids())
			section.RequiredAudience = j.GetRequiredAudience()
			section.RequiredClaimsJSON = j.GetRequiredClaimsJson()
		}
		doc.JWT = section
	case "webhook":
		w := req.GetWebhook()
		if w == nil {
			return nil, status.Error(codes.InvalidArgument, "webhook policy requires webhook block")
		}
		timeout := int(w.GetTimeoutMs())
		if timeout <= 0 {
			timeout = 5000
		}
		if timeout > 10000 {
			timeout = 10000
		}
		webhookContext, err := webhookContextJSON(w.GetContextJson())
		if err != nil {
			return nil, err
		}
		doc.Webhook = &policyWebhookField{
			URL:       w.GetUrl(),
			TimeoutMs: timeout,
			Context:   webhookContext,
		}
	}
	return json.Marshal(doc)
}

// validateWebhookURL is the save-time check for a playback-auth webhook URL.
// It applies the webhook URL rules Bosun uses for outbound webhooks
// (restream.ValidateWebhookURL) with the server's playback webhook policy.
// Foghorn applies the same policy to the address of each connection, which is
// what refuses a name that later resolves elsewhere.
func validateWebhookURL(ctx context.Context, policy restream.DestinationPolicy, raw string) error {
	if _, err := restream.ValidateWebhookURL(ctx, policy, raw); err != nil {
		if restream.ResolutionCause(err) != nil {
			return unresolvedHostError(err)
		}
		// The caller already labels the error as an invalid webhook URL.
		return errors.New(strings.TrimPrefix(err.Error(), restream.ErrInvalidWebhookURL.Error()+": "))
	}
	return nil
}

// unresolvedHostError is the public form of a failed lookup, with the
// resolver's answer kept for the log.
func unresolvedHostError(err error) error {
	return restream.NewResolutionError("the host name could not be resolved", restream.ResolutionCause(err), restream.ErrDestinationResolution)
}

// validatePublicDestinationHost is the save-time check for a tenant-supplied
// URL the platform will dial: no platform-internal hostname, and a host whose
// every resolved address the destination policy accepts. The dialing side
// applies the same policy to each connection, which covers names that
// resolve differently later.
func validatePublicDestinationHost(ctx context.Context, policy restream.DestinationPolicy, u *url.URL) error {
	host := u.Hostname()
	if host == "" {
		return errors.New("host required")
	}
	if restream.IsPlatformHostName(host) {
		return errors.New("host is operator-internal")
	}
	if err := policy.ValidateURI(ctx, u); err != nil {
		if restream.ResolutionCause(err) != nil {
			return unresolvedHostError(err)
		}
		return fmt.Errorf("host is not a public destination: %w", err)
	}
	return nil
}

func signingKeyProto(id, kid, name, alg, pubPEM, st string, createdAt, lastUsedAt, revokedAt sql.NullTime) (*commodorepb.SigningKey, error) {
	if !createdAt.Valid {
		return nil, errors.New("signing key has NULL created_at")
	}
	sk := &commodorepb.SigningKey{
		Id:           id,
		Kid:          kid,
		Name:         name,
		Algorithm:    alg,
		PublicKeyPem: pubPEM,
		Status:       st,
		CreatedAt:    createdAt.Time.UTC().Format(time.RFC3339Nano),
	}
	if lastUsedAt.Valid {
		sk.LastUsedAt = lastUsedAt.Time.UTC().Format(time.RFC3339Nano)
	}
	if revokedAt.Valid {
		sk.RevokedAt = revokedAt.Time.UTC().Format(time.RFC3339Nano)
	}
	return sk, nil
}

func listSigningKeysFromCatalog(
	ctx context.Context,
	queries *commodoredb.Queries,
	tenantID, statusFilter, afterID string,
	afterCreatedAt time.Time,
	rowLimit int32,
) ([]*commodorepb.SigningKey, error) {
	out := make([]*commodorepb.SigningKey, 0, rowLimit)
	appendKey := func(id, kid, name, algorithm, publicKeyPEM, keyStatus string, createdAt, lastUsedAt, revokedAt sql.NullTime) error {
		key, err := signingKeyProto(id, kid, name, algorithm, publicKeyPEM, keyStatus, createdAt, lastUsedAt, revokedAt)
		if err == nil {
			out = append(out, key)
		}
		return err
	}

	switch {
	case statusFilter != "" && afterID != "":
		rows, err := queries.ListSigningKeysByStatusAfter(ctx, commodoredb.ListSigningKeysByStatusAfterParams{
			TenantID: tenantID, Status: statusFilter, AfterCreatedAt: afterCreatedAt, AfterID: afterID, RowLimit: rowLimit,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := appendKey(row.ID, row.Kid, row.Name, row.Algorithm, row.PublicKeyPem, row.Status, row.CreatedAt, row.LastUsedAt, row.RevokedAt); err != nil {
				return nil, err
			}
		}
	case statusFilter != "":
		rows, err := queries.ListSigningKeysByStatus(ctx, commodoredb.ListSigningKeysByStatusParams{
			TenantID: tenantID, Status: statusFilter, RowLimit: rowLimit,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := appendKey(row.ID, row.Kid, row.Name, row.Algorithm, row.PublicKeyPem, row.Status, row.CreatedAt, row.LastUsedAt, row.RevokedAt); err != nil {
				return nil, err
			}
		}
	case afterID != "":
		rows, err := queries.ListSigningKeysAfter(ctx, commodoredb.ListSigningKeysAfterParams{
			TenantID: tenantID, AfterCreatedAt: afterCreatedAt, AfterID: afterID, RowLimit: rowLimit,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := appendKey(row.ID, row.Kid, row.Name, row.Algorithm, row.PublicKeyPem, row.Status, row.CreatedAt, row.LastUsedAt, row.RevokedAt); err != nil {
				return nil, err
			}
		}
	default:
		rows, err := queries.ListSigningKeys(ctx, commodoredb.ListSigningKeysParams{TenantID: tenantID, RowLimit: rowLimit})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := appendKey(row.ID, row.Kid, row.Name, row.Algorithm, row.PublicKeyPem, row.Status, row.CreatedAt, row.LastUsedAt, row.RevokedAt); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// errStreamOperatorBlocked marks a policy lookup that found an operator-blocked
// stream. The lookup still returns the owning tenant so the caller can hide the
// stream from other tenants before refusing.
var errStreamOperatorBlocked = errors.New("stream is blocked by the platform operator")

func (s *CommodoreServer) lookupPolicyByPlaybackID(ctx context.Context, playbackID string) ([]byte, sql.NullString, string, error) {
	queries := commodoredb.New(s.db)
	type lookup func() (string, sql.NullString, string, error)
	candidates := []struct {
		label string
		query lookup
	}{
		{"streams", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupStreamPolicyByPlaybackID(ctx, playbackID)
			if err == nil && row.OperatorBlocked {
				err = errStreamOperatorBlocked
			}
			return row.PlaybackPolicy, row.PlaybackWebhookSecretEnc, row.TenantID, err
		}},
		{"vod_assets", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupVODPolicyByPlaybackID(ctx, playbackID)
			return row.PlaybackPolicy, row.PlaybackWebhookSecretEnc, row.TenantID, err
		}},
		{"clips", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupClipPolicyByPlaybackID(ctx, playbackID)
			return row.PlaybackPolicy, row.PlaybackWebhookSecretEnc, row.TenantID, err
		}},
		{"dvr", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupDVRPolicyByPlaybackID(ctx, playbackID)
			return row.PlaybackPolicy, sql.NullString{String: row.PlaybackWebhookSecretEnc, Valid: row.PlaybackWebhookSecretEnc != ""}, row.TenantID, err
		}},
	}
	for _, candidate := range candidates {
		policy, secret, tenantID, err := candidate.query()
		if err == nil {
			return []byte(policy), secret, tenantID, nil
		}
		if errors.Is(err, errStreamOperatorBlocked) {
			return nil, sql.NullString{}, tenantID, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).WithField("playback_id", playbackID).Error("policy lookup (" + candidate.label + ") failed")
			return nil, sql.NullString{}, "", status.Errorf(codes.Internal, "database error")
		}
	}
	return nil, sql.NullString{}, "", status.Errorf(codes.NotFound, "playback id not found")
}

// lookupPolicyByInternalName mirrors lookupPolicyByPlaybackID for the
// Foghorn USER_NEW path, which has the MistServer internal stream name
// instead of the public playback_id. Searches streams, vod_assets, clips,
// dvr_recordings (using the recording's immutable policy snapshot).
func (s *CommodoreServer) lookupPolicyByInternalName(ctx context.Context, internalName string) ([]byte, sql.NullString, string, error) {
	queries := commodoredb.New(s.db)
	type lookup func() (string, sql.NullString, string, error)
	candidates := []struct {
		label string
		query lookup
	}{
		{"streams", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupStreamPolicyByInternalName(ctx, internalName)
			if err == nil && row.OperatorBlocked {
				err = errStreamOperatorBlocked
			}
			return row.PlaybackPolicy, row.PlaybackWebhookSecretEnc, row.TenantID, err
		}},
		{"vod_assets", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupVODPolicyByInternalName(ctx, internalName)
			return row.PlaybackPolicy, row.PlaybackWebhookSecretEnc, row.TenantID, err
		}},
		{"clips", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupClipPolicyByInternalName(ctx, internalName)
			return row.PlaybackPolicy, row.PlaybackWebhookSecretEnc, row.TenantID, err
		}},
		{"dvr", func() (string, sql.NullString, string, error) {
			row, err := queries.LookupDVRPolicyByInternalName(ctx, internalName)
			return row.PlaybackPolicy, sql.NullString{String: row.PlaybackWebhookSecretEnc, Valid: row.PlaybackWebhookSecretEnc != ""}, row.TenantID, err
		}},
	}
	for _, candidate := range candidates {
		policy, secret, tenantID, err := candidate.query()
		if err == nil {
			return []byte(policy), secret, tenantID, nil
		}
		if errors.Is(err, errStreamOperatorBlocked) {
			return nil, sql.NullString{}, tenantID, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).WithField("internal_name", internalName).Error("policy lookup by internal_name (" + candidate.label + ") failed")
			return nil, sql.NullString{}, "", status.Errorf(codes.Internal, "database error")
		}
	}
	return nil, sql.NullString{}, "", status.Errorf(codes.NotFound, "internal name not found")
}

// hasBlankKid reports an allowed-kid entry that names no key. No token carries
// a blank kid, so such an entry cannot be satisfied and is never read as "any
// key".
func hasBlankKid(kids []string) bool {
	for _, kid := range kids {
		if strings.TrimSpace(kid) == "" {
			return true
		}
	}
	return false
}

// validateJWTPolicyKeys refuses a JWT policy that no active key could satisfy:
// the tenant needs at least one active signing key, and every allowed kid must
// name one. A key revoked after this check is handled by the authority
// compiler, which prunes it or compiles the object to deny.
func (s *CommodoreServer) validateJWTPolicyKeys(ctx context.Context, tenantID string, allowedKids []string) error {
	keys, err := s.fetchActiveSigningKeys(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).Error("load active signing keys for jwt policy failed")
		return status.Errorf(codes.Internal, "database error")
	}
	if len(keys) == 0 {
		return status.Error(codes.FailedPrecondition, "jwt playback policy requires an active signing key; create a playback signing key first")
	}
	active := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		active[key.GetKid()] = struct{}{}
	}
	var unknown []string
	for _, kid := range sortedUnique(allowedKids) {
		if _, ok := active[kid]; !ok {
			unknown = append(unknown, kid)
		}
	}
	if len(unknown) > 0 {
		return status.Errorf(codes.FailedPrecondition, "allowed kids are not active signing keys: %s", strings.Join(unknown, ", "))
	}
	return nil
}

func (s *CommodoreServer) fetchActiveSigningKeys(ctx context.Context, tenantID string) ([]*commodorepb.PlaybackSigningKey, error) {
	rows, err := commodoredb.New(s.db).ListActivePlaybackSigningKeys(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]*commodorepb.PlaybackSigningKey, 0, len(rows))
	for _, row := range rows {
		out = append(out, &commodorepb.PlaybackSigningKey{
			Kid:          row.Kid,
			Algorithm:    row.Algorithm,
			PublicKeyPem: row.PublicKeyPem,
		})
	}
	return out, nil
}

// protectedScope is the input shape scopeInternalNames understands. The
// outbox stores the resolved name list directly, so this exists only to give
// scopeInternalNames a typed boundary for the two interesting cases:
//   - scope.all (key revoke) → empty list, Foghorn fans out across the
//     tenant's currently-protected streams.
//   - scope.target (single object whose policy changed) → that object's
//     internal_name.
type protectedScope struct {
	all    bool
	target *policyTarget
}

func protectedScopeForTarget(t policyTarget) protectedScope { return protectedScope{target: &t} }

// scopeInternalNames returns MistServer session names to invalidate. Empty
// result with scope.all=true lets Foghorn fan out across tenant live streams
// and artifact sessions from its local registries.
func (s *CommodoreServer) scopeInternalNames(ctx context.Context, tenantID string, scope protectedScope) []string {
	if scope.all || scope.target == nil {
		return nil
	}
	t := scope.target
	queries := commodoredb.New(s.db)
	var name string
	var err error
	prefix := ""
	switch t.kind {
	case "stream":
		name, err = queries.GetStreamPolicyScopeName(ctx, commodoredb.GetStreamPolicyScopeNameParams{TargetID: t.id, TenantID: tenantID})
	case "vod_asset":
		name, err = queries.GetVODPolicyScopeName(ctx, commodoredb.GetVODPolicyScopeNameParams{TargetID: t.id, TenantID: tenantID})
		prefix = "vod+"
	case "clip":
		name, err = queries.GetClipPolicyScopeName(ctx, commodoredb.GetClipPolicyScopeNameParams{TargetID: t.id, TenantID: tenantID})
		prefix = "vod+"
	default:
		return nil
	}
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id":   tenantID,
			"target_kind": t.kind,
			"target_id":   t.id,
		}).Warn("scopeInternalNames: lookup failed; falling back to all")
		return nil
	}
	if name == "" {
		return nil
	}
	if prefix != "" && !strings.HasPrefix(name, prefix) {
		name = prefix + name
	}
	return []string{name}
}

// enqueuePlaybackPolicyRefreshes queues the authorities a policy change on one
// target alters. The row triggers already queue an object whose policy columns
// changed; these refreshes also cover the stream's dependents whose compiled
// policy follows the stream without their own columns changing, and fold into
// the trigger's refresh where both exist.
func enqueuePlaybackPolicyRefreshes(ctx context.Context, queries *commodoredb.Queries, tenantID, targetKind, objectID, sourceEventID string) error {
	switch targetKind {
	case "stream":
		if err := queries.EnqueueMediaAuthorityEvent(ctx, commodoredb.LiveStreamMediaAuthorityTarget(objectID), tenantID,
			"media_object:live_stream:"+objectID+":playback_policy_changed", "commodore", sourceEventID); err != nil {
			return err
		}
		_, err := queries.EnqueueStreamPlaybackDependentRefreshes(ctx, commodoredb.EnqueueStreamPlaybackDependentRefreshesParams{
			TenantID: tenantID, StreamID: objectID, SourceEventID: sourceEventID,
		})
		return err
	case "dvr":
		// A recording without its own policy compiled from its stream's, so its
		// authority can change while its columns keep their values and its row
		// trigger stays silent. Its chapters compile from their own columns,
		// which their row triggers queue whenever this change writes new values.
		return queries.EnqueueMediaAuthorityEvent(ctx, commodoredb.ArtifactMediaAuthorityTarget(objectID), tenantID,
			"media_object:dvr:"+objectID+":playback_policy_changed", "commodore", sourceEventID)
	case "vod_asset":
		return queries.EnqueueMediaAuthorityEvent(ctx, commodoredb.ArtifactMediaAuthorityTarget(objectID), tenantID,
			"media_object:vod:"+objectID+":playback_policy_changed", "commodore", sourceEventID)
	case "clip":
		return queries.EnqueueMediaAuthorityEvent(ctx, commodoredb.ArtifactMediaAuthorityTarget(objectID), tenantID,
			"media_object:clip:"+objectID+":playback_policy_changed", "commodore", sourceEventID)
	default:
		return fmt.Errorf("unsupported playback policy target %q", targetKind)
	}
}
