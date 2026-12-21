//go:build schema_verify

package grpc

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

func TestTenantSuspensionDelivery_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	receiver := &suspensionReceiverFake{}
	f.server.suspensionReceiver = receiver
	op := f.operator()
	sync := func() string {
		t.Helper()
		state, err := f.server.AdminGetTenantAccountState(op, &commodorepb.AdminGetTenantAccountStateRequest{TenantId: f.tenant})
		if err != nil {
			t.Fatal(err)
		}
		return state.GetSuspensionSync()
	}
	due := func() {
		f.exec(`UPDATE commodore.tenant_account_states SET suspension_sync_retry_after = NULL WHERE tenant_id = $1`, f.tenant)
	}

	// A suspension recorded without a delivery is due as it is.
	f.exec(`UPDATE commodore.tenant_account_states SET suspended_at = NOW(), suspended_by = 'operator', suspension_reason = 'abuse' WHERE tenant_id = $1`, f.tenant)
	if got := sync(); got != suspensionSyncPending {
		t.Errorf("undelivered suspension reported as %q", got)
	}
	f.server.retryTenantSuspensionsOnce(t.Context())
	if !receiver.suspended || receiver.revision != 1 || sync() != suspensionSyncSynchronized {
		t.Errorf("receiver = %+v, sync = %q after the first delivery", receiver, sync())
	}
	calls := receiver.calls
	f.server.retryTenantSuspensionsOnce(t.Context())
	if receiver.calls != calls {
		t.Error("a confirmed suspension was delivered again")
	}

	receiver.err = status.Error(codes.Unavailable, "down")
	response, err := f.server.AdminUnsuspendTenant(op, &commodorepb.AdminUnsuspendTenantRequest{TenantId: f.tenant, Reason: "appeal"})
	if err != nil || response.GetQuartermasterConfirmed() || sync() != suspensionSyncRetrying {
		t.Errorf("unsuspension during an outage = %v, %v, sync %q", response, err, sync())
	}
	calls = receiver.calls
	f.server.retryTenantSuspensionsOnce(t.Context())
	if receiver.calls != calls {
		t.Error("a failed delivery was retried before its backoff ended")
	}
	receiver.err = nil
	due()
	f.server.retryTenantSuspensionsOnce(t.Context())
	if receiver.suspended || receiver.revision != 2 || sync() != suspensionSyncSynchronized {
		t.Errorf("receiver = %+v, sync = %q after recovery", receiver, sync())
	}

	response, err = f.server.AdminSuspendTenant(op, &commodorepb.AdminSuspendTenantRequest{TenantId: f.tenant, Reason: "abuse"})
	if err != nil || !response.GetQuartermasterConfirmed() || !receiver.suspended || receiver.revision != 3 {
		t.Errorf("suspension = %v, %v, receiver %+v", response, err, receiver)
	}
	// A late delivery of an older change confirms nothing and changes nothing.
	if confirmed, _ := f.server.deliverTenantSuspension(t.Context(), f.tenant, false, 2); confirmed || !receiver.suspended || sync() != suspensionSyncSynchronized { //nolint:errcheck // the refusal is the expected result
		t.Errorf("late delivery confirmed=%v, receiver %+v, sync %q", confirmed, receiver, sync())
	}

	// A receiver ahead of this database gets a higher number.
	receiver.revision, receiver.suspended = 9, true
	if response, err = f.server.AdminUnsuspendTenant(op, &commodorepb.AdminUnsuspendTenantRequest{TenantId: f.tenant, Reason: "appeal"}); err != nil || response.GetQuartermasterConfirmed() {
		t.Errorf("unsuspension below the receiver's number = %v, %v", response, err)
	}
	due()
	f.server.retryTenantSuspensionsOnce(t.Context())
	if receiver.suspended || receiver.revision != 10 || sync() != suspensionSyncSynchronized {
		t.Errorf("receiver = %+v, sync = %q after renumbering", receiver, sync())
	}
}
