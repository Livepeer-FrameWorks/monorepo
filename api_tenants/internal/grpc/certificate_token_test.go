package grpc

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

func certificateTokenRequest(t *testing.T, metadata map[string]any, ttl string) *quartermasterpb.CreateBootstrapTokenRequest {
	t.Helper()
	fields, err := structpb.NewStruct(metadata)
	if err != nil {
		t.Fatal(err)
	}
	cluster := "cluster-1"
	return &quartermasterpb.CreateBootstrapTokenRequest{Name: "certificates", Kind: "infrastructure_node", ClusterId: &cluster, Ttl: ttl, Metadata: fields}
}

// A certificate token stands for one machine, so only that machine or an
// operator makes it.
func TestCertificateTokenIsMadeOnlyForTheCallingMachine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		recorded any
		want     codes.Code
	}{
		{"the machine", fromAddress(serviceCtx(), "10.88.0.2"), "10.88.0.2", codes.OK},
		{"another machine", fromAddress(serviceCtx(), "10.88.0.9"), "10.88.0.2", codes.FailedPrecondition},
		{"loopback", fromAddress(serviceCtx(), "127.0.0.1"), "10.88.0.2", codes.FailedPrecondition},
		{"a machine without a recorded address", fromAddress(serviceCtx(), "10.88.0.2"), "", codes.FailedPrecondition},
		{"an unknown machine", fromAddress(serviceCtx(), "10.88.0.2"), nil, codes.NotFound},
		{"an operator", fromAddress(fingerprintOperatorCtx(), "127.0.0.1"), "10.88.0.2", codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, mock, metrics := newMachineServicesServer(t)
			mock.ExpectBegin()
			expectSuspension(mock, false)
			policy := mock.ExpectQuery(nodeServicePolicyQuery).WithArgs("node-1")
			if tc.recorded == nil {
				policy.WillReturnError(sql.ErrNoRows)
			} else {
				policy.WillReturnRows(sqlmock.NewRows([]string{"wireguard_ip", "platform_services"}).AddRow(tc.recorded, "{}"))
			}
			if tc.want == codes.OK {
				mock.ExpectExec("INSERT INTO quartermaster.bootstrap_tokens").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			resp, err := server.CreateBootstrapToken(tc.ctx, certificateTokenRequest(t, map[string]any{"purpose": "cert_sync", "node_id": "node-1"}, "720h"))
			if status.Code(err) != tc.want {
				t.Fatalf("CreateBootstrapToken = %v, want %v", err, tc.want)
			}
			if tc.want == codes.OK && resp.GetToken().GetExpectedIp() != "10.88.0.2" {
				t.Fatalf("expected_ip = %q", resp.GetToken().GetExpectedIp())
			}
			refused := testutil.ToFloat64(metrics.MachineCallerRefusals.WithLabelValues("create_certificate_token", "wrong_address"))
			if (refused == 1) != (tc.want == codes.FailedPrecondition) {
				t.Fatalf("refusals = %v", refused)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCertificateTokenLivesAtMostThirtyDays(t *testing.T) {
	for ttl, want := range map[string]time.Duration{"720h": 720 * time.Hour, "9000h": 720 * time.Hour, "1h": time.Hour} {
		server, mock, _ := newMachineServicesServer(t)
		mock.ExpectBegin()
		expectSuspension(mock, false)
		expectServicePolicy(mock, "node-1", "10.88.0.2", "{}")
		mock.ExpectExec("INSERT INTO quartermaster.bootstrap_tokens").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		resp, err := server.CreateBootstrapToken(fromAddress(serviceCtx(), "10.88.0.2"),
			certificateTokenRequest(t, map[string]any{"purpose": "cert_sync", "node_id": "node-1"}, ttl))
		if err != nil {
			t.Fatal(err)
		}
		if lifetime := time.Until(resp.GetToken().GetExpiresAt().AsTime()); (lifetime - want).Abs() > time.Minute {
			t.Errorf("a token asked for %s lives %s, want %s", ttl, lifetime, want)
		}
	}
}

func TestServicesMakeNoOtherPurposeBoundTokens(t *testing.T) {
	for name, metadata := range map[string]map[string]any{
		"another purpose":     {"purpose": "something", "node_id": "node-1"},
		"a purpose of 7":      {"purpose": 7, "node_id": "node-1"},
		"no machine":          {"purpose": "cert_sync"},
		"a machine of 7":      {"purpose": "cert_sync", "node_id": 7},
		"spelled differently": {"purpose": " cert_sync ", "node_id": "node-1"},
	} {
		t.Run(name, func(t *testing.T) {
			server, _, _ := newMachineServicesServer(t)
			_, err := server.CreateBootstrapToken(fromAddress(serviceCtx(), "10.88.0.2"), certificateTokenRequest(t, metadata, "1h"))
			if code := status.Code(err); code != codes.PermissionDenied && code != codes.InvalidArgument {
				t.Fatalf("CreateBootstrapToken = %v, want it refused", err)
			}
		})
	}
	t.Run("another kind", func(t *testing.T) {
		server, _, _ := newMachineServicesServer(t)
		req := certificateTokenRequest(t, map[string]any{"purpose": "cert_sync", "node_id": "node-1"}, "1h")
		req.Kind = "service"
		if _, err := server.CreateBootstrapToken(fromAddress(serviceCtx(), "10.88.0.2"), req); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "infrastructure_node") {
			t.Fatalf("CreateBootstrapToken = %v", err)
		}
	})
}
