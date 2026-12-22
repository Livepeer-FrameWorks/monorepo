package control

import (
	"crypto/x509"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type capturedPayload struct{ value []byte }

func (p *capturedPayload) Match(v driver.Value) bool {
	b, ok := v.([]byte)
	p.value = b
	return ok
}

// setupTelemetryRefresh connects edge-owned with a durable seed whose
// telemetry token expires at expiry.
func setupTelemetryRefresh(t *testing.T, expiry time.Time) (*mockStream, *conn, sqlmock.Sqlmock, func() *capturedPayload) {
	t.Helper()
	stream, c, _, _ := setupOwnedSeedConn(t)
	c.ownerTenantID = "tenant-1"
	isolateSeedVersions(t)
	key := mustGenerateTelemetryTestKey(t)
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	useFoghornConfig(t, &appconfig.Foghorn{EdgeTelemetryJWTPrivateKeyPEMB64: encodeTelemetryTestPEM("EC PRIVATE KEY", der)})
	testDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := GetDB()
	SetDB(testDB)
	t.Cleanup(func() { SetDB(previous); _ = testDB.Close() })

	durable := ownedSeedWithKey()
	durable.SeedVersion = 6
	durable.Telemetry = &commonpb.EdgeTelemetryConfig{
		Enabled: true, WriteUrl: "https://telemetry.example/api/v1/write", BearerToken: "current", ExpiresAt: expiry.Format(time.RFC3339),
	}
	encoded, err := proto.Marshal(durable)
	if err != nil {
		t.Fatal(err)
	}
	if err := SendLocalConfigSeed("edge-owned", durable); err != nil {
		t.Fatal(err)
	}
	stream.sent = nil
	return stream, c, mock, func() *capturedPayload {
		payload := &capturedPayload{}
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO foghorn.node_config_seeds")).
			WithArgs("edge-owned").WillReturnRows(sqlmock.NewRows([]string{"version_counter"}).AddRow(int64(7)))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(seed_version, 0)::bigint AS seed_version, seed_payload")).
			WithArgs("edge-owned").WillReturnRows(sqlmock.NewRows([]string{"seed_version", "seed_payload"}).AddRow(int64(6), encoded))
		mock.ExpectExec(regexp.QuoteMeta("UPDATE foghorn.node_config_seeds")).
			WithArgs(int64(7), payload, "edge-owned").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		return payload
	}
}

// A node writes metrics for as long as its token lives, so a token has to die
// soon after the control connection that renews it.
func TestEdgeTelemetryTokenIsShortLivedAndRenewedOnTheControlConnection(t *testing.T) {
	stream, c, mock, expectPersist := setupTelemetryRefresh(t, time.Now().Add(time.Hour))
	payload := expectPersist()
	if sent := RefreshLocalEdgeTelemetryTokens(logging.NewLogger()); sent != 1 || len(stream.sent) != 1 {
		t.Fatalf("refreshed %d nodes with %d messages, want 1 and 1", sent, len(stream.sent))
	}
	seed := stream.sent[0].GetConfigSeed()
	claims := &edgeTelemetryClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(seed.GetTelemetry().GetBearerToken(), claims); err != nil {
		t.Fatal(err)
	}
	if life := time.Until(claims.ExpiresAt.Time); life < 6*time.Hour || life > 24*time.Hour {
		t.Fatalf("the new token lives %s, want between 6h and 24h", life)
	}
	if claims.NodeID != "edge-owned" || claims.ClusterID != "cluster" || claims.TenantID != "tenant-1" {
		t.Fatalf("token names %q/%q/%q", claims.NodeID, claims.ClusterID, claims.TenantID)
	}
	if seed.GetSeedVersion() != 7 || len(seed.GetTlsBundles()) != 1 || seed.GetTelemetry().GetWriteUrl() != "https://telemetry.example/api/v1/write" {
		t.Fatalf("the refresh changed more than the token: %+v", seed)
	}
	var persisted ipcpb.ConfigSeed
	if err := proto.Unmarshal(payload.value, &persisted); err != nil || !proto.Equal(&persisted, seed) {
		t.Fatalf("sent seed differs from the durable one: %v", err)
	}
	// The renewed token is young, so the next check sends nothing.
	if sent := RefreshLocalEdgeTelemetryTokens(logging.NewLogger()); sent != 0 || len(stream.sent) != 1 {
		t.Fatalf("a young token was replaced: %d", sent)
	}
	// Eviction, retirement and suspension end the connection.
	c.telemetryExpiresAt.Store(0)
	delete(registry.conns, "edge-owned")
	if sent := RefreshLocalEdgeTelemetryTokens(logging.NewLogger()); sent != 0 {
		t.Fatal("a node without a control connection got a token")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type refusingStream struct{ *mockStream }

func (refusingStream) Send(*ipcpb.ControlMessage) error { return errors.New("stream is closing") }

func TestEdgeTelemetryRefreshReplacesLongLivedTokensAndRetriesFailedSends(t *testing.T) {
	stream, c, mock, expectPersist := setupTelemetryRefresh(t, time.Now().Add(300*24*time.Hour))
	expectPersist()
	c.stream = refusingStream{stream}
	if sent := RefreshLocalEdgeTelemetryTokens(logging.NewLogger()); sent != 0 {
		t.Fatal("a failed send counted as a refresh")
	}
	c.stream = stream
	isolateSeedVersions(t)
	expectPersist()
	if sent := RefreshLocalEdgeTelemetryTokens(logging.NewLogger()); sent != 1 || len(stream.sent) != 1 {
		t.Fatalf("a token that never reached the node was not sent again: %d", sent)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
