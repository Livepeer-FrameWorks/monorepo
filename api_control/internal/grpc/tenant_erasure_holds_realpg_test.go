//go:build schema_verify

package grpc

import (
	"errors"
	"strings"
	"testing"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// erasureWallet is in the checksummed form that blocklist entries store.
const erasureWallet = "0x52908400098527886E0F7030069857D2E4169EE7"

// closeWithWallet binds a wallet to the account and closes it the way
// AdminDeactivateTenant does.
func (f *erasureFixture) closeWithWallet() {
	f.t.Helper()
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NULL WHERE tenant_id=$1`, f.tenant)
	f.exec(`INSERT INTO commodore.wallet_identities(tenant_id,user_id,chain_type,wallet_address) SELECT tenant_id,id,'ethereum',$2 FROM commodore.users WHERE tenant_id=$1 LIMIT 1`, f.tenant, erasureWallet)
	q := commodoredb.New(f.db)
	if err := blockClosedTenantWalletsTx(f.t.Context(), q, f.tenant, "asked by the owner", "operator-1"); err != nil {
		f.t.Fatal(err)
	}
	if err := q.DeleteTenantWalletIdentities(f.t.Context(), f.tenant); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1`, f.tenant)
}

func (f *erasureFixture) runToEnd() {
	f.t.Helper()
	for range 6 {
		f.run()
		f.due()
	}
	if got := f.state().GetState(); got != "completed" {
		f.t.Fatalf("erasure = %v", f.state())
	}
}

// Closing an account blocks its wallets so they cannot sign up again. That is
// no sign of abuse: the block outlives the account, without naming it.
func TestTenantErasureKeepsTheWalletBlockOfAClosedAccountWithoutItsIdentity_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.closeWithWallet()
	blockers, err := f.server.erasureBlockers(t.Context(), f.tenant)
	if err != nil || len(blockers) != 0 {
		t.Fatalf("blockers = %v, %v; closing the account must not hold up its erasure", blockers, err)
	}
	other := uuid.NewString()
	f.exec(`INSERT INTO commodore.platform_blocklist(entry_type,value,reason,created_by,source_tenant_id) VALUES('wallet_address','0x8617E340B3D01FA5F11F306F4090FD50E238070D','account closed: other','op',$1)`, other)
	f.mustRequest()
	f.runToEnd()
	if n := f.count(`SELECT count(*) FROM commodore.platform_blocklist WHERE entry_type='wallet_address' AND value=$1 AND expires_at IS NULL`, erasureWallet); n != 1 {
		t.Errorf("%d entries still block the wallet, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM commodore.platform_blocklist WHERE value=$1 AND (source_tenant_id IS NOT NULL OR reason LIKE '%owner%' OR created_by LIKE '%operator-1%')`, erasureWallet); n != 0 {
		t.Error("the entry still names the account, the reason or the operator")
	}
	if n := f.count(`SELECT count(*) FROM commodore.platform_blocklist_audit WHERE source_tenant_id=$1 OR value=$2`, f.tenant, erasureWallet); n != 0 {
		t.Errorf("%d audit rows still link the wallet to the account", n)
	}
	if n := f.count(`SELECT count(*) FROM commodore.platform_blocklist WHERE source_tenant_id=$1`, other); n != 1 {
		t.Error("the entry of another account changed")
	}
}

// A decision about abuse stops the erasure until an operator names it with a
// reason. One settlement lifts one decision and no other blocker.
func TestTenantErasureSettlesAbuseDecisionsOneByOne_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.exec(`UPDATE commodore.tenant_account_states SET suspended_at=NOW(),suspended_by='op',suspension_reason='abuse' WHERE tenant_id=$1`, f.tenant)
	entry := func(kind, value string, source any) (id string) {
		t.Helper()
		if err := f.db.QueryRowContext(t.Context(), `INSERT INTO commodore.platform_blocklist(entry_type,value,reason,created_by,source_tenant_id) VALUES($1,$2,'abuse','op',$3) RETURNING id::text || '/' || left(md5('abuse op'),8)`, kind, value, source).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mailbox := entry("email", "owner@erasure.test", nil)
	card := entry("card_fingerprint", "fp_known", nil)
	entry("card_fingerprint", "fp_other", nil)
	f.cards.values = []string{"fp_known"}
	settle := func(settlements ...*commodorepb.ErasureSettlement) func(*commodorepb.AdminEraseTenantRequest) {
		return func(req *commodorepb.AdminEraseTenantRequest) { req.Settlements = settlements }
	}
	one := func(blocker, reason string) *commodorepb.ErasureSettlement {
		return &commodorepb.ErasureSettlement{Blocker: blocker, Reason: reason, SettledBy: "someone else"}
	}
	_, err := f.request(nil)
	for _, name := range []string{"suspended:1", "blocklisted:" + mailbox, "blocklisted:" + card} {
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "("+name+")") {
			t.Fatalf("request without settlements = %v, want a refusal that names %s", err, name)
		}
	}
	suspended, blockedMailbox, blockedCard := one("suspended:1", "case closed"), one("blocklisted:"+mailbox, "the block stays"), one("blocklisted:"+card, "the block stays")
	for name, tc := range map[string]struct {
		settlements []*commodorepb.ErasureSettlement
		want        codes.Code
	}{
		"one of three":                   {[]*commodorepb.ErasureSettlement{suspended}, codes.FailedPrecondition},
		"without a reason":               {[]*commodorepb.ErasureSettlement{one("suspended:1", " "), blockedMailbox, blockedCard}, codes.InvalidArgument},
		"with an address as a reason":    {[]*commodorepb.ErasureSettlement{one("suspended:1", "asked by a@b.test"), blockedMailbox, blockedCard}, codes.InvalidArgument},
		"every entry at once":            {[]*commodorepb.ErasureSettlement{suspended, one("blocklisted", "all of them")}, codes.InvalidArgument},
		"a decision that does not exist": {[]*commodorepb.ErasureSettlement{one("watched", "ended"), suspended, blockedMailbox, blockedCard}, codes.InvalidArgument},
		"the same decision twice":        {[]*commodorepb.ErasureSettlement{suspended, suspended, blockedMailbox, blockedCard}, codes.InvalidArgument},
		"open billing":                   {[]*commodorepb.ErasureSettlement{one("open_billing", "written off"), suspended, blockedMailbox, blockedCard}, codes.InvalidArgument},
	} {
		if _, err = f.request(settle(tc.settlements...)); status.Code(err) != tc.want {
			t.Errorf("settling %s: %v, want %s", name, err, tc.want)
		}
	}
	f.services["purser"].blockers = []*erasurepb.ErasureBlocker{{Code: erasureserver.BlockerOpenBilling, Detail: "an invoice is not settled"}}
	if _, err = f.request(settle(suspended, blockedMailbox, blockedCard)); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("open billing with every decision settled: %v, want a refusal", err)
	}
	f.services["purser"].blockers = nil

	got, err := f.request(settle(suspended, blockedMailbox, blockedCard))
	if err != nil {
		t.Fatal(err)
	}
	if first := got.GetSettlements(); len(first) != 3 || first[0].GetBlocker() != "suspended:1" || first[0].GetReason() != "case closed" ||
		first[0].GetSettledBy() != "operator-1" || first[0].GetSettledAt() == nil {
		t.Fatalf("settlements = %v", first)
	}
	// A decision made afterwards is a new case.
	late := entry("signup_cidr", "203.0.113.0/24", f.tenant)
	f.server.continueTenantErasuresOnce(t.Context())
	if service := f.service("bosun"); service.GetState() != "waiting" || !strings.Contains(service.GetWaitingFor(), "blocked this signup cidr") {
		t.Fatalf("bosun = %v, want it waiting for the new entry", service)
	}
	if got, err = f.request(settle(one("blocklisted:"+late, "same case"))); err != nil || len(got.GetSettlements()) != 4 {
		t.Fatalf("settling it with the recorded request = %v, %v", got.GetSettlements(), err)
	}
	// So is an entry that an operator adds again for a new reason.
	f.exec(`UPDATE commodore.platform_blocklist SET reason='abuse again' WHERE id=$1`, strings.Split(late, "/")[0])
	blockers, err := f.server.erasureBlockers(t.Context(), f.tenant)
	if err != nil || len(blockers) != 1 {
		t.Fatalf("blockers after the entry was added again = %v, %v", blockers, err)
	}
	if got, err = f.request(settle(one(blockers[0].GetName(), "same case"))); err != nil {
		t.Fatal(err)
	}
	f.runToEnd()
	if n := f.count(`SELECT count(*) FROM commodore.platform_blocklist WHERE cause IS NULL`); n != 4 {
		t.Errorf("%d blocks for abuse are left, want all 4", n)
	}
	if len(f.state().GetSettlements()) != 5 {
		t.Errorf("the finished request lists %v", f.state().GetSettlements())
	}
	if _, err = f.request(settle(one("suspended:1", "late"))); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("settling after the erasure: %v", err)
	}
}

// Without an answer from Purser a blocked card could be missed for good.
func TestTenantErasureNeedsTheCardsOfTheAccount_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.cards.err = errors.New("no answer")
	if _, err := f.request(nil); status.Code(err) != codes.Unavailable {
		t.Errorf("request = %v, want Unavailable", err)
	}
	f.server.cardFingerprints = nil
	if _, err := f.request(nil); status.Code(err) != codes.Unavailable {
		t.Errorf("request without Purser = %v, want Unavailable", err)
	}
}

// An operator's block of a wallet stays a decision about abuse when the account
// that has the wallet is closed, and closing never replaces it.
func TestClosingKeepsAnOperatorsWalletBlockAsAbuse_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.exec(`INSERT INTO commodore.platform_blocklist(entry_type,value,reason,created_by) VALUES('wallet_address',$1,'fraud','op')`, erasureWallet)
	f.closeWithWallet()
	if n := f.count(`SELECT count(*) FROM commodore.platform_blocklist WHERE value=$1 AND commodore.blocklist_cause(cause,entry_type,reason)='abuse' AND reason='fraud'`, erasureWallet); n != 1 {
		t.Fatal("closing replaced the operator's block")
	}
	blockers, err := f.server.erasureBlockers(t.Context(), f.tenant)
	if err != nil || len(blockers) != 1 || blockers[0].GetCode() != erasureserver.BlockerBlocklisted {
		t.Errorf("blockers = %v, %v, want the block of the wallet", blockers, err)
	}
}

// An operator who blocks a wallet again after its account was closed decides
// about abuse, whatever placed the first block.
func TestBlockingAWalletAgainMakesTheClosureBlockAbuse_RealPG(t *testing.T) {
	f := newErasureFixture(t)
	f.closeWithWallet()
	row, created, err := addBlocklistEntryTx(t.Context(), commodoredb.New(f.db), blocklistAdd{entryType: blocklist.WalletAddress, value: erasureWallet, reason: "fraud", actor: "op"}, true)
	if err != nil || created || row.Cause != blockedForAbuse {
		t.Fatalf("entry = %+v, created %v, %v", row, created, err)
	}
	if blockers, blockErr := f.server.erasureBlockers(t.Context(), f.tenant); blockErr != nil || len(blockers) != 1 {
		t.Errorf("blockers = %v, %v", blockers, blockErr)
	}
}

// An entry of a release that did not record the cause is told apart by what
// closing wrote as its reason.
func TestBlocklistEntriesWithoutACause_RealPG(t *testing.T) {
	for reason, blocks := range map[string]bool{"account closed: asked": false, "fraud": true} {
		f := newErasureFixture(t)
		f.exec(`INSERT INTO commodore.platform_blocklist(entry_type,value,reason,created_by,source_tenant_id) VALUES('wallet_address',$1,$2,'op',$3)`, erasureWallet, reason, f.tenant)
		f.exec(`INSERT INTO commodore.platform_blocklist_audit(entry_id,entry_type,value,action,actor,reason,source_tenant_id) SELECT id,entry_type,value,'added','op',reason,source_tenant_id FROM commodore.platform_blocklist`)
		blockers, err := f.server.erasureBlockers(t.Context(), f.tenant)
		if err != nil || (len(blockers) == 1) != blocks {
			t.Errorf("%s: blockers = %v, %v, want a block: %v", reason, blockers, err, blocks)
		}
		if blocks {
			continue
		}
		f.mustRequest()
		f.runToEnd()
		if n := f.count(`SELECT (SELECT count(*) FROM commodore.platform_blocklist WHERE source_tenant_id IS NOT NULL) + (SELECT count(*) FROM commodore.platform_blocklist_audit)`); n != 0 {
			t.Errorf("%s: %d rows still name the account", reason, n)
		}
	}
}
