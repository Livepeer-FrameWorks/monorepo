package grpc

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/jobs"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type foreverChoices struct{ tenants []string }

func (c *foreverChoices) ResolveMediaRetention(_ context.Context, req *commodorepb.ResolveMediaRetentionRequest) (*commodorepb.ResolveMediaRetentionResponse, error) {
	c.tenants = append(c.tenants, req.GetTenantId())
	resp := &commodorepb.ResolveMediaRetentionResponse{}
	for _, asset := range req.GetAssets() {
		resp.Answers = append(resp.Answers, &commodorepb.MediaRetentionAnswer{ArtifactHash: asset.GetArtifactHash(), Known: true})
	}
	return resp, nil
}

// Only a platform operator audits retention, and an audit of customer B reads
// B's media and asks for B's choices alone.
func TestAuditMediaRetentionKeepsCustomersApart(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	server, mock, done := newStatusServer(t, &fakeVodS3Client{})
	defer done()
	choices := &foreverChoices{}
	previous := retentionChoices
	retentionChoices = func() jobs.RetentionChoices { return choices }
	t.Cleanup(func() { retentionChoices = previous })

	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	for _, tenant := range []string{tenantA, tenantB, ""} {
		if _, err := server.AuditMediaRetention(customer, &foghornpb.AuditMediaRetentionRequest{TenantId: tenant}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("customer B's session audited %q: %v", tenant, err)
		}
	}
	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "op"), ctxkeys.KeyPlatformOperator, true)
	now := time.Now()
	mock.ExpectQuery("ListRetentionAudit").WithArgs(tenantB, "", sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows(
		[]string{"artifact_hash", "tenant_id", "status", "artifact_type", "stream_internal_name", "retention_until", "recording_hash", "recording_ended_at", "ended_at", "created_at"}).
		AddRow("hashb", tenantB, "completed", "dvr", "s", now, "", nil, now, now))
	resp, err := server.AuditMediaRetention(operator, &foghornpb.AuditMediaRetentionRequest{TenantId: tenantB})
	if err != nil || len(resp.GetMismatches()) != 1 || resp.GetMismatches()[0].GetTenantId() != tenantB || resp.GetMismatches()[0].GetChosenUntil() != nil || !resp.GetMismatches()[0].GetChoiceKnown() {
		t.Fatalf("audit of B: %v (%v)", resp, err)
	}
	if len(choices.tenants) != 1 || choices.tenants[0] != tenantB {
		t.Fatalf("choices were asked for %v", choices.tenants)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if _, err := server.AuditMediaRetention(operator, &foghornpb.AuditMediaRetentionRequest{TenantId: "all"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a tenant that is no UUID: %v", err)
	}
}
