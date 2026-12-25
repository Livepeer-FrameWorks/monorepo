package grpc

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

const (
	cleaningServiceToken = "test-service-token"
	cleaningRequestID    = "0d9f4c1e-6f0a-4f43-9d8b-1c5b2f1f7a10"
)

// dialCleaningServer serves the real Quartermaster gRPC server on an in-memory
// listener, so a test sees what crosses the service boundary.
func dialCleaningServer(t *testing.T) (*grpc.ClientConn, sqlmock.Sqlmock, *bytes.Buffer) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.MatchExpectationsInOrder(false)
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	workers := fwserver.NewWorkers()
	workers.Stop(t.Context())
	server, err := NewGRPCServer(t.Context(), GRPCServerConfig{
		PeerWatchContext: workers.Context(), DB: db, Logger: logger, ServiceToken: cleaningServiceToken,
		AllowInsecure: true, Metrics: &ServerMetrics{}, Workers: workers,
	})
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///quartermaster", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, mock, logs
}

func cleaningContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+cleaningServiceToken, grpcutil.RequestIDMetadataKey, cleaningRequestID)
}

func TestDatabaseFailureStaysInQuartermastersLog(t *testing.T) {
	const cause = "pq: relation quartermaster.tenants does not exist"
	conn, mock, logs := dialCleaningServer(t)
	mock.ExpectQuery(`FROM quartermaster\.tenants`).WillReturnError(errors.New(cause))

	_, err := quartermasterpb.NewTenantServiceClient(conn).GetTenant(cleaningContext(t), &quartermasterpb.GetTenantRequest{TenantId: "5eed517e-ba5e-da7a-517e-ba5eda7a0001"})
	if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "database") || strings.Contains(err.Error(), "pq") {
		t.Fatalf("GetTenant error = %v, want an Internal status without its cause", err)
	}
	if !loggedForRequest(logs, cause) {
		t.Fatalf("no log line names request %s and its cause:\n%s", cleaningRequestID, logs)
	}
}

func loggedForRequest(logs *bytes.Buffer, text string) bool {
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, cleaningRequestID) && strings.Contains(line, text) {
			return true
		}
	}
	return false
}

// A holder of an unusable token needs a new one whatever made it unusable, so
// only the log says why.
func TestUnusableEnrollmentTokensGetOneAnswer(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	columns := []string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}
	const lookup, lock = `SELECT kind, tenant_id, cluster_id, expected_ip`, `FROM quartermaster\.bootstrap_tokens[^;]*FOR UPDATE`
	for name, tc := range map[string]struct {
		usageLimit any
		usageCount int32
		expiresAt  time.Time
		usedAt     any
		reason     string
	}{
		"unknown or revoked": {reason: "not_found"},
		"used":               {nil, 1, future, past, "already_used"},
		"used up":            {int32(2), 2, future, past, "usage_exceeded"},
		"expired":            {nil, 0, past, nil, "expired"},
	} {
		for kind, call := range map[string]func(context.Context, quartermasterpb.BootstrapServiceClient) error{
			"edge_node": func(ctx context.Context, c quartermasterpb.BootstrapServiceClient) error {
				_, err := c.BootstrapEdgeNode(ctx, &quartermasterpb.BootstrapEdgeNodeRequest{Token: "token"})
				return err
			},
			"infrastructure_node": func(ctx context.Context, c quartermasterpb.BootstrapServiceClient) error {
				_, err := c.BootstrapInfrastructureNode(ctx, &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "token", NodeType: "core"})
				return err
			},
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				conn, mock, logs := dialCleaningServer(t)
				mock.ExpectBegin()
				if tc.reason == "expired" {
					locked := []string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}
					values := []driver.Value{"token-id", "tenant-1", "cluster-1", nil, int32(0), past, nil}
					if kind == "infrastructure_node" {
						locked, values = append(locked, "metadata"), append(values, "{}")
					}
					mock.ExpectQuery(lock).WillReturnRows(sqlmock.NewRows(locked).AddRow(values...))
				} else {
					mock.ExpectQuery(lock).WillReturnError(sql.ErrNoRows)
				}
				found := sqlmock.NewRows(columns)
				if tc.reason != "not_found" {
					found.AddRow(kind, "tenant-1", "cluster-1", nil, tc.expiresAt, tc.usageLimit, tc.usageCount, tc.usedAt, []byte("{}"))
				}
				mock.ExpectQuery(lookup).WillReturnRows(found)
				mock.ExpectRollback()
				err := call(cleaningContext(t), quartermasterpb.NewBootstrapServiceClient(conn))
				if got := status.Convert(err); got.Code() != codes.Unauthenticated || got.Message() != "authentication required" {
					t.Fatalf("answer = %v, want the same Unauthenticated refusal for every unusable token", err)
				}
				if !loggedForRequest(logs, `"reason":"`+tc.reason+`"`) {
					t.Fatalf("no log line gives reason %s for request %s:\n%s", tc.reason, cleaningRequestID, logs)
				}
			})
		}
	}
}

func TestEnrollmentDoesNotNameAnotherCluster(t *testing.T) {
	conn, mock, _ := dialCleaningServer(t)
	mock.MatchExpectationsInOrder(true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens[^;]*FOR UPDATE`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
			AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), time.Now().Add(time.Hour), nil))
	expectActiveEnrollmentScope(mock, "cluster-1", "tenant-1")
	mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow("foreign-cluster", "active"))
	mock.ExpectRollback()
	_, err := quartermasterpb.NewBootstrapServiceClient(conn).BootstrapEdgeNode(cleaningContext(t), &quartermasterpb.BootstrapEdgeNodeRequest{Token: "token", Hostname: "edge-1"})
	if got := status.Convert(err); got.Code() != codes.FailedPrecondition || got.Message() != "node edge-1 already exists in another cluster" {
		t.Fatalf("refusal = %v, want one that does not name the other cluster", err)
	}
}

func TestTokenValidationLogsWhyItRefused(t *testing.T) {
	conn, mock, logs := dialCleaningServer(t)
	mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens`).WillReturnError(sql.ErrNoRows)
	resp, err := quartermasterpb.NewBootstrapServiceClient(conn).ValidateBootstrapToken(cleaningContext(t), &quartermasterpb.ValidateBootstrapTokenRequest{Token: "token"})
	if err != nil || resp.GetValid() || resp.GetReason() != "not_found" {
		t.Fatalf("validation = %v, %v", resp, err)
	}
	if !loggedForRequest(logs, `"reason":"not_found"`) {
		t.Fatalf("no log line gives the reason for request %s:\n%s", cleaningRequestID, logs)
	}
}
