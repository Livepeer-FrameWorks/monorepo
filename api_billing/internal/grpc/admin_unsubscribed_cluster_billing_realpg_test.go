//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A tenant who unsubscribed before the gateway cancelled Purser billing first
// has an inactive Quartermaster access row and a cluster subscription Purser
// still bills. The report lists exactly those, and the billed subscriptions
// whose tenant has no access row at all, and never the subscriptions whose
// access is active or whose billing already stopped.
func TestAdminListUnsubscribedClusterBillingFindsBillingWithoutAccess_RealPG(t *testing.T) {
	db := startOperatorGrantDatabase(t)
	unsubscribed, subscribed, unreadable := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, row := range []struct {
		tenant, cluster, status, stripe string
	}{
		{unsubscribed, "left-early", "active", "sub_left_early"},
		{unsubscribed, "never-granted", "past_due", ""},
		{unsubscribed, "cancelled-already", "cancelled", ""},
		{unsubscribed, "still-used", "active", ""},
		{subscribed, "still-used", "active", "sub_kept"},
		{unreadable, "left-early", "active", ""},
	} {
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO purser.cluster_subscriptions(tenant_id,cluster_id,status,stripe_subscription_id) VALUES($1,$2,$3,NULLIF($4,''))`,
			row.tenant, row.cluster, row.status, row.stripe); err != nil {
			t.Fatal(err)
		}
	}
	qm := &commercialQuartermasterStub{
		access: map[string][]*quartermasterpb.TenantClusterAccessRow{
			unsubscribed: {
				{ClusterId: "left-early", IsActive: false, SubscriptionStatus: "active"},
				{ClusterId: "cancelled-already", IsActive: false},
				{ClusterId: "still-used", IsActive: true},
			},
			subscribed: {{ClusterId: "still-used", IsActive: true}},
		},
		accessErr: map[string]error{unreadable: status.Error(codes.Unavailable, "quartermaster down")},
	}
	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	server := &PurserServer{db: db, logger: logging.NewLogger(), quartermasterClient: qm}

	resp, err := server.AdminListUnsubscribedClusterBilling(operator, &purserpb.AdminListUnsubscribedClusterBillingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*purserpb.UnsubscribedClusterBilling{}
	for _, sub := range resp.GetSubscriptions() {
		got[sub.GetTenantId()+"/"+sub.GetClusterId()] = sub
	}
	if len(got) != 2 {
		t.Fatalf("listed %+v, want left-early and never-granted of the unsubscribed tenant", resp.GetSubscriptions())
	}
	left := got[unsubscribed+"/left-early"]
	if left == nil || left.GetAccessState() != "inactive" || left.GetSubscriptionStatus() != "active" || left.GetStripeSubscriptionId() != "sub_left_early" || left.GetActivatedAt() == nil {
		t.Fatalf("unsubscribed cluster reported as %+v", left)
	}
	never := got[unsubscribed+"/never-granted"]
	if never == nil || never.GetAccessState() != "no_access" || never.GetSubscriptionStatus() != "past_due" {
		t.Fatalf("cluster without access reported as %+v", never)
	}
	// Cancelled billing is not read; three billed rows of the unsubscribed
	// tenant and one of the subscribed tenant were compared.
	if resp.GetChecked() != 4 || resp.GetTruncated() {
		t.Fatalf("checked=%d truncated=%t, want 4 and false", resp.GetChecked(), resp.GetTruncated())
	}
	if unchecked := resp.GetUncheckedTenantIds(); len(unchecked) != 1 || unchecked[0] != unreadable {
		t.Fatalf("unchecked tenants %v, want only %s", unchecked, unreadable)
	}

	// The limit counts billed subscriptions and reports that more exist.
	resp, err = server.AdminListUnsubscribedClusterBilling(operator, &purserpb.AdminListUnsubscribedClusterBillingRequest{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetTruncated() || int(resp.GetChecked())+len(resp.GetUncheckedTenantIds()) > 2 {
		t.Fatalf("limited report %+v", resp)
	}

	var rows int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM purser.cluster_subscriptions WHERE status IN ('active','past_due')`).Scan(&rows); err != nil || rows != 5 {
		t.Fatalf("report changed billing: %d billed rows, err %v", rows, err)
	}

	if _, err := server.AdminListUnsubscribedClusterBilling(operator, &purserpb.AdminListUnsubscribedClusterBillingRequest{Limit: -1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative limit: %v", err)
	}
	withoutQM := &PurserServer{db: db, logger: logging.NewLogger()}
	if _, err := withoutQM.AdminListUnsubscribedClusterBilling(operator, &purserpb.AdminListUnsubscribedClusterBillingRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing quartermaster: %v", err)
	}
}
