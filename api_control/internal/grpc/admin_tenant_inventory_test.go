package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAdminGetTenantInventoryReducesURLsToSchemeAndHost(t *testing.T) {
	tenant, actor := uuid.NewString(), uuid.NewString()
	op := context.WithValue(ctxAsOperator(actor, uuid.NewString(), "owner"), ctxkeys.KeyAuthType, "jwt")
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pushKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	pullKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "pull-source-uri")
	if err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, fieldEncryptor: pushKeys, pullSourceEncryptor: pullKeys}
	pullEnc, err := pullKeys.Encrypt("rtsp://admin:hunter2@192.168.1.20:554/cam?token=pull-secret")
	if err != nil {
		t.Fatal(err)
	}
	pushEnc, err := pushKeys.Encrypt("rtmp://a.rtmp.youtube.com/live2/push-secret-key")
	if err != nil {
		t.Fatal(err)
	}
	// Sealed under the push-target purpose, so the pull-source cipher cannot open it.
	foreignEnc, err := pushKeys.Encrypt("rtmp://foreign.example/app/foreign-secret")
	if err != nil {
		t.Fatal(err)
	}
	streamA, streamB, streamC, target := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	since := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	m.ExpectQuery("ListTenantPullSourcesForInventory").WithArgs(tenant, int32(tenantInventoryEndpointLimit+1)).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "source_uri_enc", "enabled", "created_at"}).
			AddRow(streamA, pullEnc, true, created).
			AddRow(streamB, foreignEnc, false, created))
	m.ExpectQuery("ListTenantMistSourcesForInventory").WithArgs(tenant, int32(tenantInventoryEndpointLimit+1)).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "source_spec", "source_kind", "created_at"}).
			AddRow(streamC, "ts-exec:curl http://169.254.169.254/latest", "exec", created))
	m.ExpectQuery("ListTenantPushTargetsForInventory").WithArgs(tenant, int32(tenantInventoryEndpointLimit+1)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "stream_id", "platform", "target_uri", "is_enabled", "status", "created_at", "last_pushed_at"}).
			AddRow(target, streamA, "youtube", pushEnc, true, "pushing", created, created))
	m.ExpectQuery("GetTenantArtifactTotals").WithArgs(tenant, since).
		WillReturnRows(sqlmock.NewRows([]string{"clip_count", "clip_bytes", "clip_created", "dvr_count", "dvr_bytes", "dvr_created", "vod_count", "vod_bytes", "vod_created"}).
			AddRow(int64(3), int64(3000), int64(1), int64(2), int64(2000), int64(0), int64(1), int64(1000), int64(1)))

	resp, err := s.AdminGetTenantInventory(op, &commodorepb.AdminGetTenantInventoryRequest{TenantId: strings.ToUpper(tenant), Since: timestamppb.New(since)})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	encoded, err := protojson.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"hunter2", "admin", "pull-secret", "push-secret-key", "live2", "/cam", "169.254.169.254", "curl", "foreign"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("inventory leaked %q: %s", secret, encoded)
		}
	}
	if resp.GetTenantId() != tenant || resp.GetEndpointsTruncated() || len(resp.GetEndpoints()) != 4 {
		t.Fatalf("inventory=%v", resp)
	}
	pull, broken, mist, push := resp.GetEndpoints()[0], resp.GetEndpoints()[1], resp.GetEndpoints()[2], resp.GetEndpoints()[3]
	if pull.GetKind() != "pull_source" || pull.GetScheme() != "rtsp" || pull.GetHost() != "192.168.1.20:554" || !pull.GetEnabled() || pull.GetStreamId() != streamA {
		t.Errorf("pull=%v", pull)
	}
	if broken.GetUnreadable() != "decrypt_failed" || broken.GetScheme() != "" || broken.GetHost() != "" || broken.GetEnabled() {
		t.Errorf("unreadable pull=%v", broken)
	}
	if mist.GetKind() != "mist_source" || mist.GetScheme() != "ts-exec" || mist.GetHost() != "" || mist.GetPlatform() != "exec" {
		t.Errorf("mist=%v", mist)
	}
	if push.GetKind() != "push_target" || push.GetId() != target || push.GetScheme() != "rtmp" || push.GetHost() != "a.rtmp.youtube.com" ||
		push.GetPlatform() != "youtube" || push.GetStatus() != "pushing" || !push.GetLastUsedAt().AsTime().Equal(created) {
		t.Errorf("push=%v", push)
	}
	want := map[string][3]int64{"clip": {3, 3000, 1}, "dvr": {2, 2000, 0}, "vod": {1, 1000, 1}}
	for _, a := range resp.GetArtifacts() {
		if got := [3]int64{a.GetCount(), a.GetSizeBytes(), a.GetCreatedSince()}; got != want[a.GetKind()] {
			t.Errorf("%s totals=%v want %v", a.GetKind(), got, want[a.GetKind()])
		}
		delete(want, a.GetKind())
	}
	if len(want) != 0 {
		t.Errorf("missing artifact kinds %v", want)
	}
}

func TestAdminGetTenantInventoryNeedsOperatorAndTenantUUID(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &CommodoreServer{db: db}
	actor := uuid.NewString()
	op := context.WithValue(ctxAsOperator(actor, uuid.NewString(), "owner"), ctxkeys.KeyAuthType, "jwt")
	if _, err := s.AdminGetTenantInventory(op, &commodorepb.AdminGetTenantInventoryRequest{TenantId: "nope"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("malformed tenant: %v", err)
	}
	for _, auth := range []string{"service", "api_token", "jwt"} {
		denied := context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, auth), ctxkeys.KeyUserID, actor)
		if _, err := s.AdminGetTenantInventory(denied, &commodorepb.AdminGetTenantInventoryRequest{TenantId: uuid.NewString()}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v", auth, err)
		}
	}
}

func TestTenantInspectDiagnosticReadNeedsTenantUUID(t *testing.T) {
	tenant, actor := uuid.NewString(), uuid.NewString()
	ctx := context.WithValue(ctxAsOperator(actor, tenant, "owner"), ctxkeys.KeyAuthType, "jwt")
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &CommodoreServer{db: db}
	if _, err := s.AdminRecordDiagnosticRead(ctx, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "tenant-inspect", TargetId: "owner@example.com"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("tenant-inspect read of an email target: %v", err)
	}
}
