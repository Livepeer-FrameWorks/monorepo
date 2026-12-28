//go:build schema_verify

package grpc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOperatorRetentionGuardsExpiry_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,created_at,retention_until)
		VALUES ('retained-parent','dvr',$1,'completed',NOW()-INTERVAL '60 days',NOW()-INTERVAL '1 day'),
		       ('retained-chapter','vod',$1,'ready',NOW()-INTERVAL '60 days',NOW()-INTERVAL '1 day'),
		       ('unheld-chapter','vod',$1,'ready',NOW()-INTERVAL '60 days',NOW()-INTERVAL '1 day')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO foghorn.dvr_chapters(chapter_id,artifact_hash,mode,start_ms,end_ms,state,playback_artifact_hash)
		VALUES ('retained-ch','retained-parent','fixed_interval',0,1000,'frozen','retained-chapter'),
		       ('unheld-ch','retained-parent','fixed_interval',1000,2000,'frozen','unheld-chapter')`); err != nil {
		t.Fatal(err)
	}
	s := &FoghornGRPCServer{db: db, logger: logging.NewLogger()}
	q := foghorndb.New(db)
	ctx := diagnoseCtx("jwt", "operator", true)
	until := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	request := &foghornpb.RetainAssetRequest{TenantId: tenant, ArtifactHash: "retained-chapter", Until: timestamppb.New(until)}
	resp, err := s.RetainAsset(ctx, request)
	if err != nil || !resp.GetChanged() || resp.GetParentDvrHash() != "retained-parent" {
		t.Fatalf("first hold: %v, %v", resp, err)
	}
	request.Until = timestamppb.New(until.Add(-time.Hour))
	resp, err = s.RetainAsset(ctx, request)
	if err != nil || resp.GetChanged() || !resp.GetOperatorRetainUntil().AsTime().Equal(until) {
		t.Fatalf("shorter repeated hold: %v, %v", resp, err)
	}
	for _, hash := range []string{"retained-parent", "retained-chapter"} {
		if _, expiryErr := q.ExpireArtifactIfStillEligible(ctx, foghorndb.ExpireArtifactIfStillEligibleParams{ArtifactHash: hash, RetentionDays: 30}); !errors.Is(expiryErr, sql.ErrNoRows) {
			t.Fatalf("ordinary expiry accepted held %s: %v", hash, expiryErr)
		}
		if _, expiryErr := q.ExpireMediaRecoveryArtifact(ctx, foghorndb.ExpireMediaRecoveryArtifactParams{TenantID: tenant, ArtifactHash: hash, CutoffAt: time.Now()}); !errors.Is(expiryErr, sql.ErrNoRows) {
			t.Fatalf("media recovery accepted held %s: %v", hash, expiryErr)
		}
	}
	regular, err := q.ListExpiredArtifacts(ctx, foghorndb.ListExpiredArtifactsParams{RetentionDays: 30, PageLimit: 10})
	if err != nil || len(regular) != 1 || regular[0].ArtifactHash != "unheld-chapter" {
		t.Fatalf("ordinary expiry candidates: %v, %v", regular, err)
	}
	recovery, err := q.ListMediaRecoveryArtifacts(ctx, foghorndb.ListMediaRecoveryArtifactsParams{TenantID: tenant, CutoffAt: time.Now()})
	if err != nil || len(recovery) != 1 || recovery[0].ArtifactHash != "unheld-chapter" {
		t.Fatalf("media recovery candidates: %v, %v", recovery, err)
	}
	request.ArtifactHash = "retained-parent"
	resp, err = s.RetainAsset(ctx, request)
	if err != nil || !resp.GetChanged() || resp.GetChaptersExtended() != 1 {
		t.Fatalf("hold DVR and existing chapter: %v, %v", resp, err)
	}
	var actions int
	if err = db.QueryRow(`SELECT COUNT(*) FROM foghorn.operator_retention_audit WHERE tenant_id=$1 AND actor_user_id='operator'`, tenant).Scan(&actions); err != nil || actions != 2 {
		t.Fatalf("support audit count: %d, %v", actions, err)
	}
	request.TenantId = uuid.NewString()
	if _, err = s.RetainAsset(ctx, request); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("wrong tenant hold: %v", err)
	}
}
