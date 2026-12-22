//go:build schema_verify

package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOperatorReadTokenLifecycle_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	operator := uuid.NewString()
	ctx := context.WithValue(ctxAsOperator(operator, uuid.NewString(), "owner"), ctxkeys.KeyAuthType, "jwt")
	if middleware.GetUserID(ctx) != operator {
		t.Fatal("the context does not carry the operator")
	}
	s := &CommodoreServer{db: db, logger: logrus.New()}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO commodore.users (id, tenant_id, email, is_active, platform_operator) VALUES ($1, $2, 'operator@example.com', true, true)`, operator, uuid.NewString())
	create := func() *commodorepb.AdminCreateOperatorReadTokenResponse {
		t.Helper()
		created, err := s.AdminCreateOperatorReadToken(ctx, &commodorepb.AdminCreateOperatorReadTokenRequest{Name: "watcher", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	expect := func(state, value string, want bool) {
		t.Helper()
		checked, err := s.ValidateOperatorReadToken(ctx, &commodorepb.ValidateOperatorReadTokenRequest{Token: value, Scope: operatorReadScopeActivity})
		if err != nil || checked.GetValid() != want {
			t.Fatalf("%s token = %v, %v; want valid=%v", state, checked, err, want)
		}
	}
	live, expired := create(), create()
	expect("live", live.GetValue(), true)
	exec(`UPDATE commodore.operator_read_tokens SET expires_at = NOW() - INTERVAL '1 second' WHERE id = $1`, expired.GetToken().GetId())
	expect("expired", expired.GetValue(), false)
	exec(`UPDATE commodore.users SET platform_operator = false WHERE id = $1`, operator)
	expect("former operator's", live.GetValue(), false)
	exec(`UPDATE commodore.users SET platform_operator = true WHERE id = $1`, operator)
	for _, want := range []bool{true, false} {
		revoked, err := s.AdminRevokeOperatorReadToken(ctx, &commodorepb.AdminRevokeOperatorReadTokenRequest{Id: live.GetToken().GetId()})
		if err != nil || revoked.GetChanged() != want {
			t.Fatalf("revoke = %v, %v; want changed=%v", revoked, err, want)
		}
	}
	expect("revoked", live.GetValue(), false)
	listed, err := s.AdminListOperatorReadTokens(ctx, &commodorepb.AdminListOperatorReadTokensRequest{})
	if err != nil || len(listed.GetTokens()) != 2 {
		t.Fatalf("list = %v, %v", listed, err)
	}
}
