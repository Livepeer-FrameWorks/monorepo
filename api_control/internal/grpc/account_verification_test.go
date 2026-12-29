package grpc

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// trustBilling answers stream admission billing with a fixed trust level.
type trustBilling struct{ unverified bool }

func (b trustBilling) GetTenantBillingStatus(context.Context, string) (*purserpb.GetTenantBillingStatusResponse, error) {
	return &purserpb.GetTenantBillingStatusResponse{BillingModel: "postpaid", AccountUnverified: b.unverified}, nil
}

func wantVerificationRequired(t *testing.T, err error, action string) {
	t.Helper()
	if _, _, ok := grpcutil.AccountVerificationRequired(err); !ok {
		t.Fatalf("err = %v, want ACCOUNT_VERIFICATION_REQUIRED", err)
	}
	if status.Convert(err).Message() != "Verify your account (add a card with no charge, or top up) to "+action+"." {
		t.Fatalf("message = %q", status.Convert(err).Message())
	}
}

// An unverified account cannot add a restream target, and the refusal
// names the verification page.
func TestCreatePushTargetRefusedWhileUnverified(t *testing.T) {
	s, mock, _, done := newPushTargetTestServer(t)
	defer done()
	s.streamAdmissionBilling = trustBilling{unverified: true}
	_, err := s.CreatePushTarget(ctxAs("u1", testTenantID, "owner"),
		&commodorepb.CreatePushTargetRequest{StreamId: someStreamID, Name: "twitch", TargetUri: "rtmp://live.example.com/app/key"})
	wantVerificationRequired(t, err, "restream to other platforms")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("refused create touched the database: %v", err)
	}
}

// Enabling a restream target waits for verification; disabling stays open.
func TestUpdatePushTargetEnableRefusedWhileUnverified(t *testing.T) {
	s, _, _, done := newPushTargetTestServer(t)
	defer done()
	s.streamAdmissionBilling = trustBilling{unverified: true}
	enabled := true
	_, err := s.UpdatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.UpdatePushTargetRequest{Id: somePushTargetID, IsEnabled: &enabled})
	wantVerificationRequired(t, err, "restream to other platforms")
	disabled := false
	if _, err := s.UpdatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.UpdatePushTargetRequest{Id: somePushTargetID, IsEnabled: &disabled}); err != nil {
		if _, _, refused := grpcutil.AccountVerificationRequired(err); refused {
			t.Fatal("disabling a restream target was refused for an unverified account")
		}
	}
}

// A live stream of an unverified account gets an empty, complete restream
// target set, so Foghorn starts no push.
func TestGetStreamPushTargetsEmptyWhileUnverified(t *testing.T) {
	s, mock, _, done := newPushTargetTestServer(t)
	defer done()
	s.streamAdmissionBilling = trustBilling{unverified: true}
	resp, err := s.GetStreamPushTargets(pushTargetServiceContext(), &commodorepb.GetStreamPushTargetsRequest{StreamId: someStreamID, TenantId: testTenantID})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetPushTargets()) != 0 || !resp.GetPushTargetsComplete() {
		t.Fatalf("unverified restream targets = %v complete=%v", resp.GetPushTargets(), resp.GetPushTargetsComplete())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Without Purser the write cannot be judged and is refused as unavailable,
// never admitted.
func TestRequireVerifiedAccountFailsClosed(t *testing.T) {
	s := &CommodoreServer{}
	if err := s.requireVerifiedAccount(context.Background(), "tenant", grpcutil.VerifiedRestream); status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable", err)
	}
}

// An unverified account's ingest is admitted, carries its trust level to
// Foghorn, and loads no restream targets.
func TestValidateStreamKeyAdmitsUnverifiedIngestWithoutRestreams(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.streams").WithArgs("key").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false))
	mock.ExpectQuery("UPDATE commodore.streams").WithArgs("cluster-us", "claim", nil, nil, int64(activeIngestLease.Seconds()), "key").WillReturnRows(claimReserved())
	server := &CommodoreServer{db: db, logger: logrus.New(), streamAdmissionBilling: trustBilling{unverified: true}, routeCache: map[string]*clusterRoute{"tenant-id": admittingRoute("cluster-us")}, routeCacheTTL: 5 * time.Minute}
	response, err := server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{StreamKey: "key", ClusterId: "cluster-us", ClaimToken: "claim"})
	if err != nil {
		t.Fatal(err)
	}
	if !response.GetValid() || !response.GetAccountUnverified() {
		t.Fatalf("unverified ingest = valid %v unverified %v", response.GetValid(), response.GetAccountUnverified())
	}
	if len(response.GetPushTargets()) != 0 || !response.GetPushTargetsComplete() {
		t.Fatalf("unverified ingest carries restream targets %v", response.GetPushTargets())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("restream targets were read for an unverified account: %v", err)
	}
}

// A signed-in caller's resolve carries an owner preview token for the
// caller's own tenant; an anonymous viewer's carries none.
func TestOwnerPreviewTokenOnlyForSignedInCaller(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{logger: logrus.New(), mediaAuthorityKeyID: "key-1", mediaAuthorityPrivateKey: private}
	if token := s.ownerPreviewToken(context.Background()); token != nil {
		t.Fatal("anonymous viewer got an owner preview token")
	}
	token := s.ownerPreviewToken(ctxAs("u1", testTenantID, "owner"))
	if token == nil {
		t.Fatal("signed-in owner got no preview token")
	}
	trust := mediaauthority.TrustSet{"key-1": public}
	if err := mediaauthority.VerifyOwnerPreview(*token, trust, testTenantID, time.Now()); err != nil {
		t.Fatalf("owner token does not verify for the owner's tenant: %v", err)
	}
	if err := mediaauthority.VerifyOwnerPreview(*token, trust, "other-tenant", time.Now()); err == nil {
		t.Fatal("owner token verified for another tenant")
	}
}
