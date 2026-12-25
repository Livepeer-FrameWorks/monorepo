package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCredentialBearingInternalRPCsRejectJWTBeforeDatabaseAccess(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	server := &CommodoreServer{logger: logrus.New()}

	_, err := server.ResolvePullSourceByInternalName(ctx, &commodorepb.ResolvePullSourceByInternalNameRequest{InternalName: "private-stream"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ResolvePullSourceByInternalName error=%v, want PermissionDenied", err)
	}
}

func TestCommodoreServiceOnlyMethodsIncludePrivilegedCredentialRPCs(t *testing.T) {
	methods := make(map[string]bool)
	for _, method := range commodoreServiceOnlyMethods() {
		methods[method] = true
	}
	for _, method := range []string{
		commodorepb.InternalService_ValidateAPIToken_FullMethodName,
		commodorepb.InternalService_GetOrCreateWalletUser_FullMethodName,
		commodorepb.InternalService_ValidateMistAdminSession_FullMethodName,
		commodorepb.InternalService_UpdateArtifactCatalogSnapshot_FullMethodName,
		commodorepb.InternalService_ResolveStreamContext_FullMethodName,
		commodorepb.InternalService_ListManagedStreams_FullMethodName,
		commodorepb.InternalService_ResolveInternalName_FullMethodName,
		commodorepb.InternalService_RecordSigningKeyUse_FullMethodName,
		commodorepb.InternalService_RecordStreamActiveCluster_FullMethodName,
		commodorepb.InternalService_RegisterStreamThumbnailServingCell_FullMethodName,
		commodorepb.InternalService_ClearStreamActiveCluster_FullMethodName,
		commodorepb.InternalService_SyncActiveIngestPlacement_FullMethodName,
		commodorepb.InternalService_CreateUserInTenant_FullMethodName,
		commodorepb.InternalService_RecordPullSourceEvent_FullMethodName,
		commodorepb.InternalService_RequestMediaAuthorityReplay_FullMethodName,
		commodorepb.InternalService_GetStreamAbuseContexts_FullMethodName,
	} {
		if !methods[method] {
			t.Fatalf("privileged method %s is not service-only", method)
		}
	}
}

func TestRuntimeKeyringReadsHistoricalShortJWTFromLegacyOnlyChannel(t *testing.T) {
	const outgoing = "short-jwt"
	legacyCipher, err := fieldcrypt.DeriveFieldEncryptor([]byte(outgoing), "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := legacyCipher.Encrypt("rtmp://example.test/live/key")
	if err != nil {
		t.Fatal(err)
	}
	previous := map[string][]byte(nil)
	ring, err := fieldcrypt.NewFieldKeyring(
		"current", []byte("current-field-key-material-32-bytes"), previous,
		legacyFieldEncryptionSecrets([]byte("current-jwt-secret-material-32-bytes"), previous, [][]byte{[]byte(outgoing)}), "push-target-uri",
	)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := ring.Decrypt(stored)
	if err != nil || plain != "rtmp://example.test/live/key" {
		t.Fatalf("historical short JWT was not retained for legacy reads: plain=%q err=%v", plain, err)
	}
}

type countingStreamAdmissionBilling struct {
	calls   int
	expired bool
}

func TestNewCommodoreServerKeepsOptionalClientInterfacesNil(t *testing.T) {
	server := NewCommodoreServer(CommodoreServerConfig{
		Logger:               logrus.New(),
		JWTSecret:            []byte("test-only-jwt-legacy-secret"),
		FieldEncryptionKeyID: "test",
		FieldEncryptionKey:   []byte("test-only-field-encryption-secret"),
	})
	if server.streamAdmissionBilling != nil || server.authorityBillingSource != nil || server.authorityTenantSource != nil || server.authorityCommercialSource != nil {
		t.Fatalf("optional interfaces must remain nil: admission=%T billing=%T tenant=%T",
			server.streamAdmissionBilling, server.authorityBillingSource, server.authorityTenantSource)
	}
}

func (c *countingStreamAdmissionBilling) GetTenantBillingStatus(context.Context, string) (*purserpb.GetTenantBillingStatusResponse, error) {
	c.calls++
	return &purserpb.GetTenantBillingStatusResponse{BillingModel: "postpaid", GrantExpired: c.expired}, nil
}

func TestValidateStreamKey(t *testing.T) {
	ctx := serviceCtx()
	tests := []struct {
		name      string
		req       *commodorepb.ValidateStreamKeyRequest
		setupMock func(sqlmock.Sqlmock)
		assert    func(*testing.T, *commodorepb.ValidateStreamKeyResponse, error)
	}{
		{
			name: "empty_stream_key",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: ""},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatalf("expected invalid response")
				}
				if resp.Error != "stream_key required" {
					t.Fatalf("unexpected error message: %q", resp.Error)
				}
			},
		},
		{
			name: "invalid_stream_key",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: "bad-key"},
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM commodore.streams").WithArgs("bad-key").WillReturnError(sql.ErrNoRows)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatalf("expected invalid response")
				}
				if resp.Error != "Invalid stream key" {
					t.Fatalf("unexpected error message: %q", resp.Error)
				}
			},
		},
		{
			name: "inactive_user",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: "inactive-key"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
					AddRow("stream-id", "user-id", "tenant-id", "internal", false, true, "", "push", nil, nil, "", false)
				mock.ExpectQuery("FROM commodore.streams").WithArgs("inactive-key").WillReturnRows(rows)
				expectTenantSuspended(mock, "tenant-id", false)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatalf("expected invalid response")
				}
				if resp.Error != "User account is inactive" {
					t.Fatalf("unexpected error message: %q", resp.Error)
				}
			},
		},
		{
			name: "pull_stream_rejects_push_ingest",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: "pull-key"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
					AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "pull", nil, nil, "", false)
				mock.ExpectQuery("FROM commodore.streams").WithArgs("pull-key").WillReturnRows(rows)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatalf("expected invalid response")
				}
				if resp.Error != "This source mode does not accept push ingest" {
					t.Fatalf("unexpected error message: %q", resp.Error)
				}
				if resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_NON_PUSH_MODE {
					t.Fatalf("unexpected rejection reason: %s", resp.RejectionReason)
				}
			},
		},
		{
			name: "managed_stream_rejects_push_ingest",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: "managed-key"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
					AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "mist_native", nil, nil, "", false)
				mock.ExpectQuery("FROM commodore.streams").WithArgs("managed-key").WillReturnRows(rows)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatal("expected managed stream key to be rejected")
				}
				if resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_NON_PUSH_MODE {
					t.Fatalf("unexpected rejection reason: %s", resp.RejectionReason)
				}
			},
		},
		{
			name: "active_user",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: "good-key", ClusterId: "cluster-us", ClaimToken: "conn-1"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
					AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
				mock.ExpectQuery("FROM commodore.streams").WithArgs("good-key").WillReturnRows(rows)
				expectNoEnabledPushTargets(mock, "stream-id", "tenant-id")
				mock.ExpectQuery("UPDATE commodore.streams").WithArgs("cluster-us", "conn-1", nil, nil, int64(activeIngestLease.Seconds()), "good-key").
					WillReturnRows(claimReserved())
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !resp.Valid {
					t.Fatalf("expected valid response")
				}
				if resp.BillingModel != "prepaid" || !resp.IsBalanceNegative {
					t.Fatalf("unexpected billing model: %q", resp.BillingModel)
				}
				if resp.InternalName != "internal" {
					t.Fatalf("unexpected internal name: %q", resp.InternalName)
				}
			},
		},
		{
			name: "active_user_cluster_update_contended",
			req:  &commodorepb.ValidateStreamKeyRequest{StreamKey: "contended-key", ClusterId: "cluster-eu", ClaimToken: "conn-2"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
					AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
				mock.ExpectQuery("FROM commodore.streams").WithArgs("contended-key").WillReturnRows(rows)
				expectNoEnabledPushTargets(mock, "stream-id", "tenant-id")
				mock.ExpectQuery("UPDATE commodore.streams").WithArgs("cluster-eu", "conn-2", nil, nil, int64(activeIngestLease.Seconds()), "contended-key").
					WillReturnError(sql.ErrNoRows)
				mock.ExpectQuery("SELECT active_ingest_cluster_id").WithArgs("contended-key").
					WillReturnRows(sqlmock.NewRows([]string{"active_ingest_cluster_id", "active_ingest_claim_id"}).AddRow("cluster-eu", "conn-2"))
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateStreamKeyResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !resp.Valid {
					t.Fatalf("expected valid response")
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var db *sql.DB
			var mock sqlmock.Sqlmock
			if test.setupMock != nil {
				var err error
				db, mock, err = sqlmock.New()
				if err != nil {
					t.Fatalf("failed to create sqlmock: %v", err)
				}
				defer db.Close()
				test.setupMock(mock)
			}

			// Cluster admission is fail-closed: a route that will not resolve
			// returns Unavailable before any placement write. These cases test
			// admission outcomes, so the route is pre-resolved in the cache.
			server := &CommodoreServer{
				db:            db,
				logger:        logrus.New(),
				routeCache:    map[string]*clusterRoute{"tenant-id": admittingRoute("cluster-us", "cluster-eu")},
				routeCacheTTL: 5 * time.Minute,
			}
			resp, err := server.ValidateStreamKey(ctx, test.req)
			test.assert(t, resp, err)

			if test.setupMock != nil {
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("unmet expectations: %v", err)
				}
			}
		})
	}
}

func TestValidateStreamKeyIdentityOnlySkipsFullAdmissionDependencies(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("identity-key").WillReturnRows(rows)
	validationRows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("identity-key").WillReturnRows(validationRows)
	billing := &countingStreamAdmissionBilling{}
	server := &CommodoreServer{
		db:                     db,
		logger:                 logrus.New(),
		streamAdmissionBilling: billing,
	}

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-id")
	resp, err := server.ValidateStreamKey(ctx, &commodorepb.ValidateStreamKeyRequest{
		StreamKey: "identity-key", ClusterId: "must-be-cleared", ClaimToken: "must-be-cleared",
	})
	if err != nil {
		t.Fatalf("ValidateStreamKey: %v", err)
	}
	if !resp.GetValid() || resp.GetTenantId() != "tenant-id" || resp.GetStreamId() != "stream-id" {
		t.Fatalf("identity response = %+v", resp)
	}
	if resp.GetBillingModel() != "" || len(resp.GetPushTargets()) != 0 || resp.GetProcessesJson() != "" {
		t.Fatalf("identity response contains full admission material: %+v", resp)
	}
	if billing.calls != 0 {
		t.Fatalf("identity-only validation made %d Purser calls, want 0", billing.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCheckStreamKeyMasksCrossTenantIdentity(t *testing.T) {
	testStreamKeyCheckMasksCrossTenantIdentity(t, (*CommodoreServer).CheckStreamKey)
}

func testStreamKeyCheckMasksCrossTenantIdentity(t *testing.T, check func(*CommodoreServer, context.Context, *commodorepb.ValidateStreamKeyRequest) (*commodorepb.ValidateStreamKeyResponse, error)) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.streams").WithArgs("foreign-key").WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
			AddRow("foreign-stream", "foreign-user", "tenant-b", "foreign", true, false, "pk_foreign", "push", nil, nil, "", false),
	)
	server := &CommodoreServer{db: db, logger: logrus.New()}
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-a")
	resp, err := check(server, ctx, &commodorepb.ValidateStreamKeyRequest{StreamKey: "foreign-key"})
	if err != nil {
		t.Fatalf("CheckStreamKey: %v", err)
	}
	if resp.GetValid() || resp.GetTenantId() != "" || resp.GetStreamId() != "" {
		t.Fatalf("cross-tenant key leaked identity: %+v", resp)
	}
}

func TestCheckStreamKeyMasksCrossTenantIdentityForAPITokenServiceHop(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.streams").WithArgs("foreign-api-key").WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
			AddRow("foreign-stream", "foreign-user", "tenant-b", "foreign", false, false, "pk_foreign", "push", nil, nil, "", false),
	)
	server := &CommodoreServer{db: db, logger: logrus.New()}
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-a")
	resp, err := server.CheckStreamKey(ctx, &commodorepb.ValidateStreamKeyRequest{StreamKey: "foreign-api-key"})
	if err != nil {
		t.Fatalf("CheckStreamKey: %v", err)
	}
	if resp.GetValid() || resp.GetTenantId() != "" || resp.GetStreamId() != "" || resp.GetRejectionReason() != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY {
		t.Fatalf("API-token service hop leaked cross-tenant validity details: %+v", resp)
	}
}

func TestResolveStreamContext(t *testing.T) {
	ctx := context.Background()
	cols := []string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "requires_auth", "active_ingest_cluster_id", "lease_fresh", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "tenant_suspended", "operator_blocked"}
	tests := []struct {
		name      string
		req       *commodorepb.ResolveStreamContextRequest
		setupMock func(sqlmock.Sqlmock)
		wantErr   bool
		assert    func(*testing.T, *commodorepb.ResolveStreamContextResponse)
	}{
		{
			name:    "no_identifier",
			req:     &commodorepb.ResolveStreamContextRequest{},
			wantErr: true,
		},
		{
			name:    "empty_stream_id",
			req:     &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamId{StreamId: ""}},
			wantErr: true,
		},
		{
			name: "stream_not_found",
			req:  &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamId{StreamId: "missing"}},
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).WithArgs(int64(activeIngestLease.Seconds()), "stream_id", "missing").WillReturnError(sql.ErrNoRows)
			},
			assert: func(t *testing.T, resp *commodorepb.ResolveStreamContextResponse) {
				if resp.Admitted {
					t.Fatalf("expected admitted=false for missing stream")
				}
				if resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY {
					t.Fatalf("unexpected rejection reason: %v", resp.RejectionReason)
				}
			},
		},
		{
			name: "suspended_tenant",
			req:  &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: "pk_suspended"}},
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).WithArgs(int64(activeIngestLease.Seconds()), "stream_key", "pk_suspended").
					WillReturnRows(sqlmock.NewRows(cols).AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_suspended", "push", false, nil, false, nil, nil, "", true, false))
			},
			assert: func(t *testing.T, resp *commodorepb.ResolveStreamContextResponse) {
				if resp.Admitted || resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED || resp.AdmissionReason != refusal.Suspended().Message {
					t.Fatalf("suspended tenant = %+v", resp)
				}
			},
		},
		{
			name: "inactive_user",
			req:  &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: "pk_inactive"}},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(cols).
					AddRow("stream-id", "user-id", "tenant-id", "internal", false, true, "pk_inactive", "mist_native", false, nil, false, nil, nil, "", false, false)
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).WithArgs(int64(activeIngestLease.Seconds()), "stream_key", "pk_inactive").WillReturnRows(rows)
			},
			assert: func(t *testing.T, resp *commodorepb.ResolveStreamContextResponse) {
				if resp.Admitted {
					t.Fatalf("expected admitted=false for inactive user")
				}
				if resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_USER_INACTIVE {
					t.Fatalf("unexpected rejection reason: %v", resp.RejectionReason)
				}
				if resp.StreamId != "stream-id" || resp.TenantId != "tenant-id" {
					t.Fatalf("identity fields not populated on rejection: %+v", resp)
				}
			},
		},
		{
			// nil purserClient ⇒ fail-closed-as-transient. ValidateStreamKey
			// can default to postpaid/active when Purser isn't wired (push
			// ingest re-evaluates every PUSH_REWRITE), but ResolveStreamContext
			// must not admit because the caller is the managed-stream
			// reconciler running every 30s on always-on streams.
			name:    "nil_purser_fails_closed_as_transient",
			req:     &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_InternalName{InternalName: "internal-name-1"}},
			wantErr: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(cols).
					AddRow("stream-id", "user-id", "tenant-id", "internal-name-1", true, false, "pk_demo", "mist_native", false, nil, false, nil, nil, "", false, false)
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).WithArgs(int64(activeIngestLease.Seconds()), "internal_name", "internal-name-1").WillReturnRows(rows)
			},
		},
		{
			// Fail-closed-as-transient: when a cluster_id is supplied but
			// the cluster route lookup fails (Quartermaster unavailable in
			// this test, since quartermasterClient is nil), the RPC must
			// return codes.Unavailable rather than silently admit. Foghorn's
			// reconciler treats this as transient and preserves any prior
			// applied state instead of newly Applying onto an unverified
			// cluster.
			name:    "cluster_id_with_route_lookup_failure_fails_closed",
			req:     &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_InternalName{InternalName: "internal-name-2"}, ClusterId: "cluster-edge"},
			wantErr: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(cols).
					AddRow("stream-id", "user-id", "tenant-id", "internal-name-2", true, false, "pk_demo", "mist_native", true, nil, false, nil, nil, "", false, false)
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).WithArgs(int64(activeIngestLease.Seconds()), "internal_name", "internal-name-2").WillReturnRows(rows)
			},
		},
		{
			name:    "empty_stream_key",
			req:     &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: ""}},
			wantErr: true,
		},
		{
			// The stream-key identifier is what ingest-endpoint resolution
			// uses, so it must resolve the same identity the other identifiers
			// do — without ValidateStreamKey's placement claim.
			name: "stream_key_resolves_identity",
			req:  &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: "sk_live_1"}},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(cols).
					AddRow("stream-id", "user-id", "tenant-id", "internal", false, true, "pk_demo", "push", false, nil, false, nil, nil, "", false, false)
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).
					WithArgs(int64(activeIngestLease.Seconds()), "stream_key", "sk_live_1").WillReturnRows(rows)
			},
			assert: func(t *testing.T, resp *commodorepb.ResolveStreamContextResponse) {
				if resp.StreamId != "stream-id" || resp.TenantId != "tenant-id" || resp.IngestMode != "push" {
					t.Fatalf("identity not populated from stream key: %+v", resp)
				}
			},
		},
		{
			name: "managed_stream_key_is_not_publish_intent",
			req:  &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: "managed-key"}},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(cols).
					AddRow("stream-id", "user-id", "tenant-id", "managed", true, true, "pk_managed", "mist_native", false, nil, false, nil, nil, "", false, false)
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).
					WithArgs(int64(activeIngestLease.Seconds()), "stream_key", "managed-key").WillReturnRows(rows)
			},
			assert: func(t *testing.T, resp *commodorepb.ResolveStreamContextResponse) {
				if resp.Admitted {
					t.Fatal("expected managed source to reject key-based publishing")
				}
				if resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_NON_PUSH_MODE {
					t.Fatalf("unexpected rejection reason: %v", resp.RejectionReason)
				}
			},
		},
		{
			name: "stream_key_not_found",
			req:  &commodorepb.ResolveStreamContextRequest{Identifier: &commodorepb.ResolveStreamContextRequest_StreamKey{StreamKey: "sk_bogus"}},
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(`ResolveStreamContextByIdentifier`).
					WithArgs(int64(activeIngestLease.Seconds()), "stream_key", "sk_bogus").WillReturnError(sql.ErrNoRows)
			},
			assert: func(t *testing.T, resp *commodorepb.ResolveStreamContextResponse) {
				if resp.Admitted {
					t.Fatalf("expected admitted=false for unknown stream key")
				}
				if resp.RejectionReason != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY {
					t.Fatalf("unexpected rejection reason: %v", resp.RejectionReason)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var db *sql.DB
			var mock sqlmock.Sqlmock
			if test.setupMock != nil {
				var err error
				db, mock, err = sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
				if err != nil {
					t.Fatalf("failed to create sqlmock: %v", err)
				}
				defer db.Close()
				test.setupMock(mock)
			}

			server := &CommodoreServer{db: db, logger: logrus.New()}
			resp, err := server.ResolveStreamContext(ctx, test.req)
			if test.wantErr {
				if err == nil {
					t.Fatalf("expected error, got resp=%+v", resp)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			test.assert(t, resp)

			if test.setupMock != nil {
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("unmet expectations: %v", err)
				}
			}
		})
	}
}

func TestListManagedStreams(t *testing.T) {
	ctx := context.Background()
	cols := []string{
		"id", "playback_id", "internal_name", "tenant_id",
		"ingest_mode", "source_spec", "source_kind", "always_on",
		"placement_count", "allowed_cluster_ids",
	}

	t.Run("empty_cluster_id_rejected", func(t *testing.T) {
		server := &CommodoreServer{logger: logrus.New()}
		_, err := server.ListManagedStreams(ctx, &commodorepb.ListManagedStreamsRequest{ClusterId: ""})
		if err == nil {
			t.Fatal("expected InvalidArgument for empty cluster_id")
		}
	})

	t.Run("returns_rows_for_cluster", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		// Two rows pinned to cluster-edge: the request scope. A row whose
		// allowed_cluster_ids does NOT include "cluster-edge" would never
		// be returned by the SQL (no $1 = ANY clause match), so the test
		// does not need to mock such a row — that's the new invariant
		// (empty list no longer auto-eligible for every cluster).
		mock.ExpectQuery(`FROM commodore\.streams s.*JOIN commodore\.stream_mist_sources`).
			WithArgs("cluster-edge").
			WillReturnRows(sqlmock.NewRows(cols).
				AddRow(
					"stream-1", "frameworks-demo", "internal-1", "tenant-system",
					"mist_native",
					"ts-exec:ffmpeg -re -stream_loop -1 -i /var/lib/frameworks/demo/clip.mp4 -c copy -f mpegts -",
					"exec", true, int32(1),
					"{cluster-edge}",
				).
				AddRow(
					"stream-2", "linear-2", "internal-2", "tenant-system",
					"mist_native",
					"ts-exec:cat /dev/null",
					"exec", true, int32(2),
					"{cluster-edge}",
				))

		server := &CommodoreServer{db: db, logger: logrus.New()}
		resp, err := server.ListManagedStreams(ctx, &commodorepb.ListManagedStreamsRequest{ClusterId: "cluster-edge"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Streams) != 2 {
			t.Fatalf("want 2 streams, got %d", len(resp.Streams))
		}
		if resp.Streams[0].GetStreamId() != "stream-1" || resp.Streams[0].GetPlacementCount() != 1 {
			t.Fatalf("stream-1 not populated correctly: %+v", resp.Streams[0])
		}
		if resp.Streams[1].GetPlacementCount() != 2 ||
			len(resp.Streams[1].GetAllowedClusterIds()) != 1 ||
			resp.Streams[1].GetAllowedClusterIds()[0] != "cluster-edge" {
			t.Fatalf("stream-2 not populated correctly: %+v", resp.Streams[1])
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

func TestMergeTenantResourceLimitsPreservesPlanCapsWhenOverrideIsPartial(t *testing.T) {
	merged := mergeTenantResourceLimits(
		&tenantlimitspb.TenantResourceLimits{MaxStreams: 3, MaxViewers: 200},
		&tenantlimitspb.TenantResourceLimits{MaxStreams: 5},
	)
	if merged.GetMaxStreams() != 5 || merged.GetMaxViewers() != 200 {
		t.Fatalf("merged limits = streams:%d viewers:%d, want streams:5 viewers:200",
			merged.GetMaxStreams(), merged.GetMaxViewers())
	}
}

func TestMergeTenantResourceLimitsAllowsOverrideOnly(t *testing.T) {
	merged := mergeTenantResourceLimits(nil, &tenantlimitspb.TenantResourceLimits{MaxViewers: 50})
	if merged.GetMaxStreams() != 0 || merged.GetMaxViewers() != 50 {
		t.Fatalf("merged limits = streams:%d viewers:%d, want streams:0 viewers:50",
			merged.GetMaxStreams(), merged.GetMaxViewers())
	}
}

func TestValidateAPIToken(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		req       *commodorepb.ValidateAPITokenRequest
		setupMock func(sqlmock.Sqlmock)
		assert    func(*testing.T, *commodorepb.ValidateAPITokenResponse, error)
	}{
		{
			name: "empty_token",
			req:  &commodorepb.ValidateAPITokenRequest{Token: ""},
			assert: func(t *testing.T, resp *commodorepb.ValidateAPITokenResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatalf("expected invalid response")
				}
			},
		},
		{
			name: "invalid_token",
			req:  &commodorepb.ValidateAPITokenRequest{Token: "bad-token"},
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("bad-token")).WillReturnError(sql.ErrNoRows)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateAPITokenResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.Valid {
					t.Fatalf("expected invalid response")
				}
			},
		},
		{
			name: "valid_token",
			req:  &commodorepb.ValidateAPITokenRequest{Token: "good-token"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(apiTokenContextColumns).
					AddRow("token-id", "user-id", "tenant-id", "{read,write}", "user@example.com", "admin", false, false, true, false, true)
				mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("good-token")).WillReturnRows(rows)
				mock.ExpectExec("UPDATE commodore.api_tokens").WithArgs("token-id", "tenant-id").WillReturnResult(sqlmock.NewResult(1, 1))
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateAPITokenResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !resp.Valid {
					t.Fatalf("expected valid response")
				}
				if resp.Email != "user@example.com" || resp.Role != "admin" {
					t.Fatalf("unexpected user details: %q %q", resp.Email, resp.Role)
				}
				if resp.TenantId != "tenant-id" || resp.UserId != "user-id" {
					t.Fatalf("unexpected ids: %q %q", resp.TenantId, resp.UserId)
				}
				if len(resp.Permissions) != 2 || strings.Join(resp.Permissions, ",") != strings.Join([]string{"read", "write"}, ",") {
					t.Fatalf("unexpected permissions: %v", resp.Permissions)
				}
			},
		},
		{
			name: "removed_user_invalidates_token",
			req:  &commodorepb.ValidateAPITokenRequest{Token: "orphaned-token"},
			setupMock: func(mock sqlmock.Sqlmock) {
				// The owner join finds no user in the token's tenant.
				mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("orphaned-token")).WillReturnError(sql.ErrNoRows)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateAPITokenResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.GetValid() || resp.GetAccountDeactivated() {
					t.Fatal("token owned by a removed user must be invalid, not deactivated")
				}
			},
		},
		{
			name: "deactivated_user_reports_deactivation",
			req:  &commodorepb.ValidateAPITokenRequest{Token: "deactivated-token"},
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(apiTokenContextColumns).
					AddRow("token-id", "user-id", "tenant-id", "{read}", "user@example.com", "admin", false, false, false, false, false)
				mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("deactivated-token")).WillReturnRows(rows)
			},
			assert: func(t *testing.T, resp *commodorepb.ValidateAPITokenResponse, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if resp.GetValid() || !resp.GetAccountDeactivated() || !resp.GetUserDeactivated() || resp.GetUserId() != "" {
					t.Fatalf("deactivated owner's token = %+v, want invalid with account_deactivated", resp)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var db *sql.DB
			var mock sqlmock.Sqlmock
			if test.setupMock != nil {
				var err error
				db, mock, err = sqlmock.New()
				if err != nil {
					t.Fatalf("failed to create sqlmock: %v", err)
				}
				defer db.Close()
				test.setupMock(mock)
			}

			server := &CommodoreServer{db: db, logger: logrus.New()}
			resp, err := server.ValidateAPIToken(ctx, test.req)
			test.assert(t, resp, err)

			if test.setupMock != nil {
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("unmet expectations: %v", err)
				}
			}
		})
	}
}

func TestResolveArtifactPlaybackID_PopulatesClusterPeersFromCachedRoute(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"clip_hash", "internal_name", "tenant_id", "user_id", "stream_id", "origin_cluster_id", "requires_auth", "parent_stream_internal_name"}).
		AddRow("clip-hash", "clip-internal", "tenant-1", "user-1", "stream-1", "cluster-origin", false, "parent-internal")
	mock.ExpectQuery("FROM commodore.clips").WithArgs("playback-1").WillReturnRows(rows)

	server := &CommodoreServer{
		db:            db,
		logger:        logrus.New(),
		routeCache:    map[string]*clusterRoute{},
		routeCacheTTL: 5 * time.Minute,
	}
	server.routeCache["tenant-1"] = &clusterRoute{
		clusterPeers:   []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-origin"}},
		admissionPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-origin"}, {ClusterId: "cluster-degraded", HealthStatus: "degraded"}},
		resolvedAt:     time.Now(),
	}

	resp, err := server.ResolveArtifactPlaybackID(ctx, &commodorepb.ResolveArtifactPlaybackIDRequest{PlaybackId: "playback-1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Found {
		t.Fatal("expected found response")
	}
	if len(resp.ClusterPeers) != 1 || resp.ClusterPeers[0].GetClusterId() != "cluster-origin" {
		t.Fatalf("expected cluster peers from route cache, got %+v", resp.ClusterPeers)
	}
	if len(resp.AuthorityClusterPeers) != 2 {
		t.Fatalf("expected static authority peers from route cache, got %+v", resp.AuthorityClusterPeers)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestValidateStreamKey_OriginClusterUsesIngestClusterWhenProvided(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", "fixed_interval", int32(7200), "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("good-key").WillReturnRows(rows)
	expectNoEnabledPushTargets(mock, "stream-id", "tenant-id")
	mock.ExpectQuery("SET active_ingest_cluster_id").WithArgs("cluster-ingest", "conn-ingest", nil, nil, int64(activeIngestLease.Seconds()), "good-key").
		WillReturnRows(claimReserved())

	server := &CommodoreServer{
		db:     db,
		logger: logrus.New(),
		routeCache: map[string]*clusterRoute{
			"tenant-id": {
				clusterID: "cluster-primary",
				clusterPeers: []*clusterpeerpb.TenantClusterPeer{
					{ClusterId: "cluster-primary", ClusterType: "edge", HealthStatus: "healthy"},
					{ClusterId: "cluster-ingest", ClusterType: "edge", HealthStatus: "healthy"},
				},
				admissionPeers: []*clusterpeerpb.TenantClusterPeer{
					{ClusterId: "cluster-primary", ClusterType: "edge", HealthStatus: "healthy"},
					{ClusterId: "cluster-ingest", ClusterType: "edge", HealthStatus: "healthy"},
				},
				resolvedAt:          time.Now(),
				admissionResolvedAt: time.Now(),
			},
		},
		routeCacheTTL: 5 * time.Minute,
	}

	resp, err := server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{
		StreamKey:  "good-key",
		ClusterId:  "cluster-ingest",
		ClaimToken: "conn-ingest",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetOriginClusterId() != "cluster-ingest" {
		t.Fatalf("expected origin cluster to match ingest cluster, got %q", resp.GetOriginClusterId())
	}
	// PUSH_REWRITE's auto-started recording snapshots the stream's chapter policy.
	if resp.GetDvrChapterMode() != "fixed_interval" || resp.GetDvrChapterIntervalSeconds() != 7200 {
		t.Fatalf("chapter policy = (%q, %d), want (fixed_interval, 7200)", resp.GetDvrChapterMode(), resp.GetDvrChapterIntervalSeconds())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// Plain key validation is identity-only. The GraphQL and MCP validate tools and
// Foghorn's tenant-scoped session lookup call this RPC with no cluster id; it
// must neither resolve routing/config nor take the 30-second placement lease.
// PUSH_REWRITE's full admission names its cluster and stays the only claimant.
func TestValidateStreamKey_WithoutClusterDoesNotClaimPlacement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("good-key").WillReturnRows(rows)
	// Registered so it can be asserted UNFULFILLED below: sqlmock's
	// ExpectationsWereMet reports expectations that did not happen, but says
	// nothing about unexpected calls, so "expect the claim, require that it
	// never ran" is what actually detects a regression here.
	mock.ExpectQuery("SET active_ingest_cluster_id").
		WillReturnRows(claimReserved())

	server := &CommodoreServer{
		db:     db,
		logger: logrus.New(),
		routeCache: map[string]*clusterRoute{
			"tenant-id": {
				clusterID: "cluster-primary",
				clusterPeers: []*clusterpeerpb.TenantClusterPeer{
					{ClusterId: "cluster-primary"},
				},
				resolvedAt:          time.Now(),
				admissionResolvedAt: time.Now(),
			},
		},
		routeCacheTTL: 5 * time.Minute,
	}

	resp, err := server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{
		StreamKey: "good-key",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.GetValid() {
		t.Fatalf("expected the key to validate: %+v", resp)
	}
	if resp.GetOriginClusterId() != "" || len(resp.GetClusterPeers()) != 0 {
		t.Fatalf("identity-only validation returned routing material: %+v", resp)
	}

	if err := mock.ExpectationsWereMet(); err == nil {
		t.Fatal("validation without a cluster claimed ingest placement; PUSH_REWRITE must be the only claimant")
	}
}

func TestValidateStreamKey_RejectsControlPlaneClusterForLiveIngest(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("good-key").WillReturnRows(rows)
	server := &CommodoreServer{
		db:     db,
		logger: logrus.New(),
		routeCache: map[string]*clusterRoute{
			"tenant-id": {
				clusterID: "demo-media",
				clusterPeers: []*clusterpeerpb.TenantClusterPeer{
					{ClusterId: "central-primary", ClusterType: "central", HealthStatus: "healthy"},
					{ClusterId: "demo-media", ClusterType: "edge", HealthStatus: "healthy"},
				},
				admissionPeers: []*clusterpeerpb.TenantClusterPeer{
					{ClusterId: "central-primary", ClusterType: "central", HealthStatus: "healthy"},
					{ClusterId: "demo-media", ClusterType: "edge", HealthStatus: "healthy"},
				},
				resolvedAt:          time.Now(),
				admissionResolvedAt: time.Now(),
			},
		},
		routeCacheTTL: 5 * time.Minute,
	}

	resp, err := server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{
		StreamKey:  "good-key",
		ClusterId:  "central-primary",
		ClaimToken: "conn-media",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetValid() || resp.GetRejectionReason() != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH {
		t.Fatalf("control-plane cluster admission = %+v, want class-mismatch denial", resp)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSelectActiveIngestCluster(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name      string
		clusterID sql.NullString
		updatedAt sql.NullTime
		wantID    string
		wantOK    bool
	}{
		{
			name:      "fresh cluster",
			clusterID: sql.NullString{String: "cluster-a", Valid: true},
			updatedAt: sql.NullTime{Time: now.Add(-30 * time.Second), Valid: true},
			wantID:    "cluster-a",
			wantOK:    true,
		},
		{
			name:      "stale cluster",
			clusterID: sql.NullString{String: "cluster-a", Valid: true},
			updatedAt: sql.NullTime{Time: now.Add(-(activeIngestClusterFreshnessWindow + time.Second)), Valid: true},
			wantOK:    false,
		},
		{
			name:      "missing timestamp",
			clusterID: sql.NullString{String: "cluster-a", Valid: true},
			updatedAt: sql.NullTime{},
			wantOK:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotID, gotOK := selectActiveIngestCluster(tc.clusterID, tc.updatedAt, now)
			if gotOK != tc.wantOK {
				t.Fatalf("expected ok=%v, got %v", tc.wantOK, gotOK)
			}
			if gotID != tc.wantID {
				t.Fatalf("expected cluster id %q, got %q", tc.wantID, gotID)
			}
		})
	}
}

// claimReserved is the pre-state the claim statement returns when nothing held
// the claim, so this call reserved it. Ownership semantics themselves are proven
// against a real Postgres in active_ingest_claim_realpg_test.go — sqlmock can be
// told what to return, it cannot show what the SQL would do.
func claimReserved() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"prev_cluster", "prev_token", "prev_fresh", "publisher_lease_epoch"}).
		AddRow(nil, nil, false, 1)
}

// admittingRoute is a cached route that admits each named cluster: entitled by
// plan and healthy.
func admittingRoute(clusterIDs ...string) *clusterRoute {
	peers := make([]*clusterpeerpb.TenantClusterPeer, 0, len(clusterIDs))
	for _, id := range clusterIDs {
		peers = append(peers, &clusterpeerpb.TenantClusterPeer{ClusterId: id, ClusterType: "edge", HealthStatus: "healthy"})
	}
	return &clusterRoute{
		clusterID:           clusterIDs[0],
		admissionPeers:      peers,
		clusterPeers:        peers,
		resolvedAt:          time.Now(),
		admissionResolvedAt: time.Now(),
	}
}

// A push must not slip past cluster entitlement while the control plane is
// down. Falling through on a route-lookup failure would let a direct
// RTMP/SRT/WHIP publish bypass the gate the resolver applies AND take the
// placement lease on an unverified cluster.
func TestValidateStreamKey_RouteFailureIsTransientAndWritesNoPlacement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("good-key").WillReturnRows(rows)
	// Registered so an unexpected placement write is caught rather than ignored:
	// ExpectationsWereMet only reports UNFULFILLED expectations, so the check
	// below asserts it stayed unfulfilled.
	mock.ExpectQuery("UPDATE commodore.streams").WillReturnRows(claimReserved())

	// quartermasterClient nil ⇒ the route cannot resolve.
	server := &CommodoreServer{
		db:            db,
		logger:        logrus.New(),
		routeCache:    map[string]*clusterRoute{},
		routeCacheTTL: 5 * time.Minute,
	}

	_, err = server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{
		StreamKey:  "good-key",
		ClusterId:  "cluster-us",
		ClaimToken: "conn-route-fail",
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable", err)
	}
	if mock.ExpectationsWereMet() == nil {
		t.Fatal("placement was written despite an unresolved entitlement route")
	}
}

func TestValidateStreamKey_PushTargetLoadFailureIsTransientAndWritesNoPlacement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows := sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
		AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false)
	mock.ExpectQuery("FROM commodore.streams").WithArgs("good-key").WillReturnRows(rows)
	mock.ExpectQuery("FROM commodore.push_targets").WithArgs("stream-id", "tenant-id").WillReturnError(context.DeadlineExceeded)
	server := &CommodoreServer{
		db: db, logger: logrus.New(),
		routeCache: map[string]*clusterRoute{"tenant-id": admittingRoute("cluster-us")}, routeCacheTTL: 5 * time.Minute,
	}
	_, err = server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{
		StreamKey: "good-key", ClusterId: "cluster-us", ClaimToken: "conn-target-load-fail",
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err=%v, want Unavailable", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateStreamKeyGrantExpiryUsesPaymentRequiredReason(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("FROM commodore.streams").WithArgs("key").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).AddRow("stream-id", "user-id", "tenant-id", "internal", true, true, "pk_test123", "push", nil, nil, "", false))
			if !expired {
				expectNoEnabledPushTargets(mock, "stream-id", "tenant-id")
				mock.ExpectQuery("UPDATE commodore.streams").WithArgs("cluster-us", "claim", nil, nil, int64(activeIngestLease.Seconds()), "key").WillReturnRows(claimReserved())
			}
			billing := &countingStreamAdmissionBilling{expired: expired}
			server := &CommodoreServer{db: db, logger: logrus.New(), streamAdmissionBilling: billing, routeCache: map[string]*clusterRoute{"tenant-id": admittingRoute("cluster-us")}, routeCacheTTL: 5 * time.Minute}
			response, err := server.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{StreamKey: "key", ClusterId: "cluster-us", ClaimToken: "claim"})
			if err != nil {
				t.Fatal(err)
			}
			if expired {
				if response.GetValid() || response.GetRejectionReason() != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_GRANT_EXPIRED {
					t.Fatalf("expired grant used a different publisher refusal: %+v", response)
				}
			} else if !response.GetValid() {
				t.Fatalf("active subscription refused: %+v", response)
			}
			if billing.calls != 1 {
				t.Fatalf("billing calls=%d", billing.calls)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
