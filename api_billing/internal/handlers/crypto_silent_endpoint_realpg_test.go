//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/fx"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// depositWallet stores a prepaid USDC wallet on network for a tenant with no
// balance, quoted at 1250 EUR cents for 15 USDC, and its scan cursor at block 100.
func depositWallet(t *testing.T, db *sql.DB, network, address string) string {
	t.Helper()
	now := time.Now().UTC()
	tenantID := prepaidTenant(t, db, "active", 0)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO purser.hd_wallet_state (id, xpub, next_index) VALUES (1, 'xpub-silent', 20)
		  ON CONFLICT (id) DO UPDATE SET xpub = EXCLUDED.xpub`, nil},
		{`INSERT INTO purser.crypto_wallets (
			id, tenant_id, purpose, expected_amount_cents, asset, network, wallet_address,
			derivation_index, derivation_xpub, status, expires_at, expected_amount_base_units,
			quoted_price_usd, quoted_at, quote_source, credited_amount_currency, tax_document_kind,
			tax_profile_snapshot,
			original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date
		) VALUES ($1, $2, 'prepaid', 1000, 'USDC', $3, $4, 12, 'xpub-silent', 'pending',
		          NOW() + INTERVAL '1 hour', 15000000, 1, $5, 'one_to_one', 'EUR', 'simplified', '{}',
		          1000, 'GBP', 1250, 0.8, 'ecb', $6)`,
			[]any{uuid.NewString(), tenantID, network, address, now.Add(-time.Hour), fx.Date(now.AddDate(0, 0, -1))}},
		{`INSERT INTO purser.crypto_scan_cursors (network, next_block) VALUES ($1, 100)`, []any{network}},
	} {
		if _, err := db.ExecContext(t.Context(), statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	storeRates(t, db, now, map[string]string{"USD": "1.0000", "GBP": "0.8000"})
	return tenantID
}

// serveNetwork points a network's single RPC setting and endpoint list at urls.
func serveNetwork(t *testing.T, name string, urls ...string) NetworkConfig {
	t.Helper()
	return configureEndpoints(t, Networks[name], urls...)
}

// The only endpoint of two networks never answers. A finalized deposit on the
// third network is credited all the same.
func TestSilentNetworksDoNotHoldUpCreditsOnOthers_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	chain := newFakeChain(110)
	chain.chainID = Networks["arbitrum"].ChainID
	network := serveNetwork(t, "arbitrum", chain.serve(t))
	for _, other := range DepositNetworks(false) {
		if other.Name != network.Name {
			serveNetwork(t, other.Name, silentEndpoint(t))
		}
	}
	chain.logs = append(chain.logs, fakeUSDCTransferLog(network, quorumTestAddress, 15_000_000, 105, chain))
	tenantID := depositWallet(t, db, network.Name, quorumTestAddress)

	monitor := &CryptoMonitor{
		db: db, logger: logging.NewLogger(), rpc: NewRPCClient(), stopCh: make(chan struct{}),
		priceFeed: NewPriceFeed(nil, logging.NewLogger()),
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); monitor.Start(ctx) }()
	defer func() { cancel(); <-stopped }()

	started := time.Now()
	for balanceOf(t, db, tenantID) != 1250 {
		if time.Since(started) > 8*time.Second {
			t.Fatalf("balance = %d EUR cents %s after the deposit was final, want 1250", balanceOf(t, db, tenantID), time.Since(started).Round(time.Second))
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("credited after %s", time.Since(started).Round(time.Millisecond))
}

// The endpoint stops answering in the middle of a scan. The block range stays
// unscanned, the next tick scans it, and its deposit is credited once.
func TestRangeIsRescannedAfterATimeoutAndCreditedOnce_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	chain := newFakeChain(110)
	var silent atomic.Bool
	silent.Store(true)
	url := interceptEndpoint(t, chain.serve(t), func(body string) bool {
		return !silent.Load() || !strings.Contains(body, "eth_getLogs")
	})
	network := configureQuorumEndpoints(t, url)
	chain.logs = append(chain.logs, fakeUSDCTransferLog(network, quorumTestAddress, 15_000_000, 105, chain))
	tenantID := depositWallet(t, db, network.Name, quorumTestAddress)
	monitor := &CryptoMonitor{
		db: db, logger: logging.NewLogger(), rpc: &RPCClient{silenceLimit: 300 * time.Millisecond},
		priceFeed: NewPriceFeed(nil, logging.NewLogger()),
	}
	nextBlock := func() (next int64) {
		if err := db.QueryRowContext(t.Context(), `SELECT next_block FROM purser.crypto_scan_cursors WHERE network = $1`, network.Name).Scan(&next); err != nil {
			t.Fatal(err)
		}
		return next
	}

	monitor.scanNetworkDeposits(t.Context(), network)
	if next, balance := nextBlock(), balanceOf(t, db, tenantID); next != 100 || balance != 0 {
		t.Fatalf("after a timeout: next block %d, balance %d; want 100 and 0", next, balance)
	}
	silent.Store(false)
	for range 3 {
		monitor.scanNetworkDeposits(t.Context(), network)
		if next, balance := nextBlock(), balanceOf(t, db, tenantID); next != 111 || balance != 1250 {
			t.Fatalf("after recovery: next block %d, balance %d; want 111 and 1250", next, balance)
		}
	}
}
