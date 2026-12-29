//go:build schema_verify

package handlers

import (
	"database/sql"
	"fmt"
	"io"
	"math/big"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const (
	scanPayer    = "0xabababababababababababababababababababab"
	scanTreasury = "0xcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
)

// issueAddresses stores expired deposit wallets for the addresses and the
// network's cursor, whose next block is next.
func issueAddresses(t *testing.T, db *sql.DB, network NetworkConfig, chain *fakeChain, next int64, addresses ...string) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO purser.hd_wallet_state (id, xpub, next_index) VALUES (1, 'xpub-range', 20) ON CONFLICT (id) DO NOTHING`)
	tenantID := prepaidTenant(t, db, "active", 0)
	for index, address := range addresses {
		walletID := uuid.NewString()
		exec(`INSERT INTO purser.crypto_wallets (
			id, tenant_id, purpose, expected_amount_cents, asset, network, wallet_address,
			derivation_index, derivation_xpub, status, expires_at, expected_amount_base_units,
			quoted_price_usd, quoted_at, quote_source, credited_amount_currency, tax_document_kind, tax_profile_snapshot,
			original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date
		) VALUES ($1, $2, 'prepaid', 1000, 'ETH', $3, $4, $5, 'xpub-range', 'expired', NOW() - INTERVAL '1 day', 15000000, 1, NOW() - INTERVAL '2 days', 'chainlink', 'EUR', 'simplified', '{}',
			1000, 'EUR', 1000, 1, 'identity', CURRENT_DATE)`,
			walletID, tenantID, network.Name, address, 1000+index)
		exec(`INSERT INTO purser.crypto_native_balance_checks (network, address, wallet_id) VALUES ($1, $2, $3)`, network.Name, address, walletID)
	}
	exec(`INSERT INTO purser.crypto_scan_cursors (network, next_block, last_scanned_block, last_scanned_block_hash, safe_head_block, scanned_at)
		VALUES ($1, $2, $3, $4, $3, NOW() - INTERVAL '1 day')`, network.Name, next, next-1, chain.blockHash(next-1))
}

func newScanMonitor(db *sql.DB) *CryptoMonitor {
	return &CryptoMonitor{db: db, logger: logging.NewLogger(), rpc: NewRPCClient(), priceFeed: NewPriceFeed(nil, logging.NewLogger())}
}

func nextScanBlock(t *testing.T, db *sql.DB, network NetworkConfig) (next int64) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `SELECT next_block FROM purser.crypto_scan_cursors WHERE network = $1`, network.Name).Scan(&next); err != nil {
		t.Fatal(err)
	}
	return next
}

func lastScanError(t *testing.T, db *sql.DB, network NetworkConfig) string {
	t.Helper()
	var message sql.NullString
	if err := db.QueryRowContext(t.Context(), `SELECT last_error FROM purser.crypto_scan_cursors WHERE network = $1`, network.Name).Scan(&message); err != nil {
		t.Fatal(err)
	}
	return message.String
}

// recordedDeposits lists the canonical transfers recorded from the chain, one
// line per event.
func recordedDeposits(t *testing.T, db *sql.DB, network NetworkConfig) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT asset, block_number, to_address, amount_base_units::text
		FROM purser.crypto_deposit_events WHERE network = $1 AND canonical AND log_index > -2`, network.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	deposits := []string{}
	for rows.Next() {
		var asset, to, amount string
		var block int64
		if err := rows.Scan(&asset, &block, &to, &amount); err != nil {
			t.Fatal(err)
		}
		deposits = append(deposits, fmt.Sprintf("%s %d %s %s", asset, block, to[len(to)-2:], amount))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(deposits)
	return deposits
}

func wantDeposits(t *testing.T, db *sql.DB, network NetworkConfig, want ...string) {
	t.Helper()
	sort.Strings(want)
	if got := recordedDeposits(t, db, network); strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("recorded deposits:\n got %q\nwant %q", got, want)
	}
}

// scanToHead ticks until the cursor passes the finalized head, at most ticks times.
func scanToHead(t *testing.T, db *sql.DB, monitor *CryptoMonitor, network NetworkConfig, head int64, ticks int) {
	t.Helper()
	for range ticks {
		monitor.scanNetworkDeposits(t.Context(), network)
		if nextScanBlock(t, db, network) == head+1 {
			return
		}
	}
	t.Fatalf("cursor at %d after %d ticks, want %d; last error %q", nextScanBlock(t, db, network), ticks, head+1, lastScanError(t, db, network))
}

func addressNumber(number int) string { return fmt.Sprintf("0x%040x", 0xd100+number) }

// A gap of hundreds of thousands of blocks is caught up without reading full
// blocks when nothing native arrived, whether or not the endpoint still has
// state for the old blocks.
func TestDepositScanCatchesUpALongGapCheaply_RealPG(t *testing.T) {
	for name, stateBlocks := range map[string]int64{"state of every block": 0, "recent state only": 128} {
		t.Run(name, func(t *testing.T) {
			db := startPurserUsageRealPG(t)
			const head = int64(700_000)
			chain := newFakeChain(head)
			chain.stateBlocks = stateBlocks
			network := configureQuorumEndpoints(t, chain.serve(t))
			chain.logs = append(chain.logs,
				fakeUSDCTransferLog(network, addressNumber(1), 7, 100_000, chain),
				fakeUSDCTransferLog(network, addressNumber(1), 8, 432_100, chain),
				fakeUSDCTransferLog(network, addressNumber(0), 9, head, chain))
			issueAddresses(t, db, network, chain, 100_000, addressNumber(0), addressNumber(1))
			scanToHead(t, db, newScanMonitor(db), network, head, 3)
			wantDeposits(t, db, network, "USDC 100000 01 7", "USDC 432100 01 8", "USDC 700000 00 9")
			if got := chain.callCount("full block"); got != 0 {
				t.Errorf("%d full blocks read for a gap without native transfers", got)
			}
			if got := chain.requestCount(); got > 200 {
				t.Errorf("%d requests for a gap of 600000 blocks", got)
			}
		})
	}
}

// Every kind of deposit in a range is recorded once, however the range is
// read, and a restart or another pass records nothing twice.
func TestDepositScanFindsEveryDepositOnce_RealPG(t *testing.T) {
	const first, head = int64(10_000), int64(24_000)
	for name, stateBlocks := range map[string]int64{"with historical state": 0, "without historical state": 100} {
		t.Run(name, func(t *testing.T) {
			db := startPurserUsageRealPG(t)
			chain := newFakeChain(head)
			chain.stateBlocks = stateBlocks
			network := configureQuorumEndpoints(t, chain.serve(t))
			addresses := make([]string, 8)
			for index := range addresses {
				addresses[index] = addressNumber(index)
			}
			// 0: first and last block of the range. 1: several in one block and
			// one more. 2: a deposit that its own sweep empties again. 3: an
			// internal transfer, then a visible one. 4: reverted and zero value.
			// 5: swept before the range, then funded with what it held before.
			// 6: USDC only. 7: nothing.
			chain.transfer(first, scanPayer, addresses[0], 11)
			chain.transfer(head, scanPayer, addresses[0], 12)
			chain.transfer(13_000, scanPayer, addresses[1], 21)
			chain.transfer(13_000, scanPayer, addresses[1], 22)
			chain.transfer(13_001, scanPayer, addresses[1], 23)
			chain.transfer(15_000, scanPayer, addresses[2], 31)
			chain.transfer(15_500, addresses[2], scanTreasury, 31)
			chain.internal[16_000] = map[string]int64{addresses[3]: 41}
			chain.transfer(17_000, scanPayer, addresses[3], 42)
			chain.receipts[chain.transfer(18_000, scanPayer, addresses[4], 51)] = "0x0"
			chain.transfer(18_001, scanPayer, addresses[4], 0)
			chain.transfer(5_000, scanPayer, addresses[5], 61)
			chain.transfer(6_000, addresses[5], scanTreasury, 61)
			chain.transfer(19_000, scanPayer, addresses[5], 61)
			chain.logs = append(chain.logs, fakeUSDCTransferLog(network, addresses[6], 71, first, chain),
				fakeUSDCTransferLog(network, addresses[6], 72, head, chain))
			issueAddresses(t, db, network, chain, first, addresses...)
			want := []string{
				"ETH 10000 00 11", "ETH 24000 00 12", "ETH 13000 01 21", "ETH 13000 01 22", "ETH 13001 01 23",
				"ETH 15000 02 31", "ETH 17000 03 42", "ETH 19000 05 61", "USDC 10000 06 71", "USDC 24000 06 72",
			}
			scanToHead(t, db, newScanMonitor(db), network, head, 4)
			wantDeposits(t, db, network, want...)
			if stateBlocks == 0 {
				if got := chain.callCount("full block"); got > 200 {
					t.Errorf("%d full blocks read of %d although state narrows the search", got, head-first+1)
				}
			}

			// The next range, seen by a new process, holds one more deposit.
			chain.mu.Lock()
			chain.finalized = head + 1_000
			chain.transfer(head+500, scanPayer, addresses[7], 81)
			chain.mu.Unlock()
			scanToHead(t, db, newScanMonitor(db), network, head+1_000, 2)
			wantDeposits(t, db, network, append(want, "ETH 24500 07 81")...)
		})
	}
}

// A deposit deep in a gap is found on an endpoint without state for that
// depth, and once it explains the balance the rest of the gap needs no blocks.
func TestDepositScanStopsReadingBlocksOnceTheBalanceIsExplained_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(300_000)
	chain := newFakeChain(head)
	chain.stateBlocks = 128
	network := configureQuorumEndpoints(t, chain.serve(t))
	chain.transfer(100_250, scanPayer, addressNumber(0), 5)
	issueAddresses(t, db, network, chain, 100_000, addressNumber(0))
	scanToHead(t, db, newScanMonitor(db), network, head, 4)
	wantDeposits(t, db, network, "ETH 100250 00 5")
	if got := chain.callCount("full block"); got == 0 || got > 300 {
		t.Errorf("%d full blocks read, want only those up to the deposit", got)
	}
}

// An account that carries code can send value without a transaction of its own,
// so an unchanged balance proves nothing and its blocks are read.
func TestDepositScanReadsBlocksForADelegatedAccount_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(1_500)
	chain := newFakeChain(head)
	network := configureQuorumEndpoints(t, chain.serve(t))
	address := addressNumber(0)
	chain.nonces[address] = 1
	chain.codes[address] = "0xef0100" + strings.Repeat("11", 20)
	chain.transfer(1_200, scanPayer, address, 5)
	chain.internal[1_300] = map[string]int64{address: -5}
	issueAddresses(t, db, network, chain, 1_000, address)
	if _, err := db.ExecContext(t.Context(), `UPDATE purser.crypto_native_balance_checks SET block_number = 999, block_hash = $1,
		balance_base_units = 0, nonce = 1, checked_at = NOW()`, chain.blockHash(999)); err != nil {
		t.Fatal(err)
	}
	scanToHead(t, db, newScanMonitor(db), network, head, 2)
	wantDeposits(t, db, network, "ETH 1200 00 5")
}

// Blocks too large for one batch do not hold the cursor.
func TestDepositScanPassesBlocksLargerThanABatch_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(1_400)
	chain := newFakeChain(head)
	chain.stateBlocks = 10
	chain.batchBytes = 40_000
	chain.blockPadding = func(number int64) int { return int(number*31%7) * 2_000 }
	network := configureQuorumEndpoints(t, chain.serve(t))
	chain.transfer(1_350, scanPayer, addressNumber(0), 5)
	issueAddresses(t, db, network, chain, 1_000, addressNumber(0))
	scanToHead(t, db, newScanMonitor(db), network, head, 3)
	wantDeposits(t, db, network, "ETH 1350 00 5")
}

// A rate-limited network is left alone for a while. What was scanned before
// the limit stays scanned, and a new process continues from there.
func TestDepositScanBacksOffWhenRateLimited_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(200_000)
	chain := newFakeChain(head)
	network := configureQuorumEndpoints(t, chain.serve(t))
	issueAddresses(t, db, network, chain, 100_000, addressNumber(0))
	served := 0
	limited := func(writer http.ResponseWriter, _ string) bool {
		if served++; served <= 12 {
			return false
		}
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(writer, `{"error":{"code":429,"message":"Too Many Requests"}}`)
		return true
	}
	chain.intercept = limited
	monitor := newScanMonitor(db)
	monitor.scanNetworkDeposits(t.Context(), network)
	reached, requests := nextScanBlock(t, db, network), chain.requestCount()
	if reached <= 100_000 || reached > head {
		t.Fatalf("cursor at %d after a tick cut short by a rate limit, want the steps before it kept", reached)
	}
	for range 5 {
		monitor.scanNetworkDeposits(t.Context(), network)
	}
	if got := chain.requestCount(); got != requests {
		t.Fatalf("%d more requests in the ticks right after a 429, want none", got-requests)
	}
	if got := nextScanBlock(t, db, network); got != reached {
		t.Fatalf("cursor moved from %d to %d", reached, got)
	}
	chain.mu.Lock()
	chain.intercept = nil
	chain.mu.Unlock()
	scanToHead(t, db, newScanMonitor(db), network, head, 2)
}

// The endpoints must agree on the history and on every balance, nonce and
// deposit the scan relies on; otherwise the cursor stays.
func TestDepositScanCommitsNothingEndpointsDisagreeOn_RealPG(t *testing.T) {
	const first, head = int64(1_000), int64(1_500)
	address := addressNumber(0)
	for name, change := range map[string]func(*fakeChain, NetworkConfig){
		"balance":        func(chain *fakeChain, _ NetworkConfig) { chain.internal[1_200] = map[string]int64{address: 9} },
		"nonce":          func(chain *fakeChain, _ NetworkConfig) { chain.nonces[address] = 1 },
		"block hash":     func(chain *fakeChain, _ NetworkConfig) { chain.fork = 1 },
		"native deposit": func(chain *fakeChain, _ NetworkConfig) { chain.transfer(1_200, scanPayer, address, 9) },
		"USDC deposit": func(chain *fakeChain, network NetworkConfig) {
			chain.logs = append(chain.logs, fakeUSDCTransferLog(network, address, 9, 1_200, chain))
		},
	} {
		for _, endpoints := range []int{2, 3} {
			t.Run(fmt.Sprintf("%s, %d endpoints", name, endpoints), func(t *testing.T) {
				db := startPurserUsageRealPG(t)
				chains := make([]*fakeChain, endpoints)
				urls := make([]string, endpoints)
				for index := range chains {
					chains[index] = newFakeChain(head)
					urls[index] = chains[index].serve(t)
				}
				network := configureQuorumEndpoints(t, urls...)
				change(chains[0], network)
				if endpoints == 3 {
					chains[2].fork = 7
				}
				issueAddresses(t, db, network, chains[1], first, address)
				newScanMonitor(db).scanNetworkDeposits(t.Context(), network)
				if got := nextScanBlock(t, db, network); got != first {
					t.Fatalf("cursor moved to %d", got)
				}
				wantDeposits(t, db, network)
				if message := lastScanError(t, db, network); !strings.Contains(message, "no RPC quorum") {
					t.Fatalf("last error = %q, want a missing quorum", message)
				}
			})
		}
	}
}

// Two endpoints agree while the third invents a deposit and lacks old state.
func TestDepositScanFollowsTheAgreeingMajority_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(30_000)
	address := addressNumber(0)
	chains := []*fakeChain{newFakeChain(head), newFakeChain(head), newFakeChain(head)}
	network := configureQuorumEndpoints(t, chains[0].serve(t), chains[1].serve(t), chains[2].serve(t))
	for _, chain := range chains[:2] {
		chain.transfer(12_345, scanPayer, address, 5)
	}
	chains[2].stateBlocks = 64
	chains[2].transfer(12_346, scanPayer, address, 500)
	issueAddresses(t, db, network, chains[0], 1_000, address)
	scanToHead(t, db, newScanMonitor(db), network, head, 2)
	wantDeposits(t, db, network, "ETH 12345 00 5")
}

// A cursor on a block that is no longer canonical is rewound, and the
// replacement blocks are scanned in full, whatever the process remembered.
func TestDepositScanRewindsAfterAReorg_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(1_500)
	chain := newFakeChain(head)
	network := configureQuorumEndpoints(t, chain.serve(t))
	address := addressNumber(0)
	chain.transfer(head-1, scanPayer, address, 5)
	issueAddresses(t, db, network, chain, 1_000, address)
	monitor := newScanMonitor(db)
	scanToHead(t, db, monitor, network, head, 1)
	wantDeposits(t, db, network, "ETH 1499 00 5")

	chain.mu.Lock()
	chain.fork = 1
	delete(chain.txs, head-1)
	chain.transfer(head, scanPayer, address, 6)
	chain.mu.Unlock()
	monitor.scanNetworkDeposits(t.Context(), network)
	scanToHead(t, db, monitor, network, head, 1)
	wantDeposits(t, db, network, "ETH 1500 00 6")
	var hash string
	if err := db.QueryRowContext(t.Context(), `SELECT last_scanned_block_hash FROM purser.crypto_scan_cursors WHERE network = $1`, network.Name).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash != chain.blockHash(head) {
		t.Fatalf("cursor hash = %s, want the new chain's", hash)
	}
}

// A failure before the first cursor exists must not leave one at the start of
// the chain.
func TestDepositScanStartsAtTheHeadAfterAnEarlyFailure_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(5_000_000)
	chain := newFakeChain(head)
	network := configureQuorumEndpoints(t, chain.serve(t))
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.hd_wallet_state (id, xpub, next_index) VALUES (1, 'xpub-range', 0)`); err != nil {
		t.Fatal(err)
	}
	chain.intercept = func(writer http.ResponseWriter, _ string) bool {
		writer.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	newScanMonitor(db).scanNetworkDeposits(t.Context(), network)
	chain.mu.Lock()
	chain.intercept = nil
	chain.mu.Unlock()
	newScanMonitor(db).scanNetworkDeposits(t.Context(), network)
	if got := nextScanBlock(t, db, network); got != head+1 {
		t.Fatalf("cursor at %d after the endpoint recovered, want %d", got, head+1)
	}
}

func caughtUpMonitor(db *sql.DB) (*CryptoMonitor, *prometheus.GaugeVec) {
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_caught_up"}, []string{"network"})
	monitor := newScanMonitor(db)
	monitor.metrics = &PurserMetrics{CryptoScannerCaughtUp: gauge}
	return monitor, gauge
}

// The caught-up time comes from the cursor row, so a restart while the cursor
// is stuck does not look like a recovery.
func TestDepositScanCaughtUpTimeSurvivesARestart_RealPG(t *testing.T) {
	const head = int64(1_500)
	unavailable := func(writer http.ResponseWriter, _ string) bool {
		writer.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	t.Run("stuck cursor", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		chain := newFakeChain(head)
		network := configureQuorumEndpoints(t, chain.serve(t))
		issueAddresses(t, db, network, chain, 1_000, addressNumber(0))
		stamped := time.Now().Add(-24 * time.Hour)
		var during float64
		monitor, gauge := caughtUpMonitor(db)
		chain.intercept = func(writer http.ResponseWriter, body string) bool {
			during = testutil.ToFloat64(gauge.WithLabelValues(network.Name))
			return unavailable(writer, body)
		}
		monitor.scanNetworkDeposits(t.Context(), network)
		after := testutil.ToFloat64(gauge.WithLabelValues(network.Name))
		for when, got := range map[string]float64{"during the first tick": during, "after it": after} {
			if off := time.Unix(int64(got), 0).Sub(stamped).Abs(); off > time.Minute {
				t.Errorf("caught-up time %s = %s, want the cursor's %s", when, time.Unix(int64(got), 0), stamped)
			}
		}
		chain.mu.Lock()
		chain.intercept = nil
		chain.mu.Unlock()
		scanToHead(t, db, monitor, network, head, 1)
		if got := testutil.ToFloat64(gauge.WithLabelValues(network.Name)); time.Since(time.Unix(int64(got), 0)) > time.Minute {
			t.Errorf("caught-up time after reaching the head = %s", time.Unix(int64(got), 0))
		}
	})
	t.Run("never caught up", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		chain := newFakeChain(head)
		network := configureQuorumEndpoints(t, chain.serve(t))
		issueAddresses(t, db, network, chain, 1_000, addressNumber(0))
		for _, statement := range []string{
			`UPDATE purser.crypto_scan_cursors SET scanned_at = NULL`,
			`UPDATE purser.crypto_wallets SET created_at = NOW() - INTERVAL '3 hours'`,
		} {
			if _, err := db.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
		}
		chain.intercept = unavailable
		monitor, gauge := caughtUpMonitor(db)
		monitor.scanNetworkDeposits(t.Context(), network)
		got := time.Unix(int64(testutil.ToFloat64(gauge.WithLabelValues(network.Name))), 0)
		if age := time.Since(got); age < 2*time.Hour || age > 4*time.Hour {
			t.Errorf("a network never caught up shows age %s, want the 3 hours since its first address", age)
		}
	})
	t.Run("no wallet key", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		chain := newFakeChain(head)
		network := configureQuorumEndpoints(t, chain.serve(t))
		issueAddresses(t, db, network, chain, 1_000, addressNumber(0))
		monitor, gauge := caughtUpMonitor(db)
		chain.intercept = unavailable
		monitor.scanNetworkDeposits(t.Context(), network)
		if _, err := db.ExecContext(t.Context(), `DELETE FROM purser.hd_wallet_state`); err != nil {
			t.Fatal(err)
		}
		monitor.scanNetworkDeposits(t.Context(), network)
		if got := testutil.CollectAndCount(gauge); got != 0 {
			t.Errorf("an inactive scanner exports %d caught-up times", got)
		}
	})
}

// Whatever mix of deposits, sweeps, internal transfers, state depth, endpoint
// limits, rate limits and restarts a scan meets, it records exactly the chain's
// visible transfers to the known addresses.
func TestDepositScanMatchesTheChain_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	for seed := range int64(60) {
		random := rand.New(rand.NewPCG(uint64(seed), 7))
		for _, table := range []string{"crypto_deposit_events", "crypto_native_balance_checks", "crypto_scan_cursors", "crypto_wallets"} {
			if _, err := db.ExecContext(t.Context(), `DELETE FROM purser.`+table); err != nil {
				t.Fatal(err)
			}
		}
		const first = int64(20_000)
		head := first + 200 + random.Int64N(30_000)
		chain := newFakeChain(head)
		chain.stateBlocks = []int64{0, 0, 64, 3_000}[random.IntN(4)]
		chain.logRange = []int64{0, 0, 700}[random.IntN(3)]
		chain.batchBytes = []int{0, 30_000}[random.IntN(2)]
		network := configureQuorumEndpoints(t, chain.serve(t))
		addresses := make([]string, 1+random.IntN(20))
		for index := range addresses {
			addresses[index] = addressNumber(index)
		}
		var want []string
		last := head + 5_000
		for range random.IntN(25) {
			address := addresses[random.IntN(len(addresses))]
			suffix := address[len(address)-2:]
			block := first + random.Int64N(last-first+1)
			amount := 1 + random.Int64N(3)
			switch random.IntN(8) {
			case 0:
				chain.internal[block] = map[string]int64{address: amount}
			case 1:
				chain.receipts[chain.transfer(block, scanPayer, address, amount)] = "0x0"
			case 2:
				log := fakeUSDCTransferLog(network, address, amount, block, chain)
				log.TxHash = fmt.Sprintf("0x%064x", 1<<40+random.Int64())
				chain.logs = append(chain.logs, log)
				want = append(want, fmt.Sprintf("USDC %d %s %d", block, suffix, amount))
			case 3, 4:
				// A deposit that the address's own transaction empties again.
				chain.transfer(block, scanPayer, address, amount)
				want = append(want, fmt.Sprintf("ETH %d %s %d", block, suffix, amount))
				chain.transfer(min(block+random.Int64N(2_000), last), address, scanTreasury, amount)
			default:
				chain.transfer(block, scanPayer, address, amount)
				want = append(want, fmt.Sprintf("ETH %d %s %d", block, suffix, amount))
			}
		}
		issueAddresses(t, db, network, chain, first, addresses...)
		requests := 0
		chain.mu.Lock()
		chain.intercept = func(writer http.ResponseWriter, _ string) bool {
			if requests++; requests%97 != 0 {
				return false
			}
			writer.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		chain.mu.Unlock()
		monitor := newScanMonitor(db)
		for tick := 0; nextScanBlock(t, db, network) <= last; tick++ {
			if tick == 200 {
				t.Fatalf("seed %d: cursor at %d of %d, last error %q", seed, nextScanBlock(t, db, network), last, lastScanError(t, db, network))
			}
			if random.IntN(4) == 0 {
				monitor = newScanMonitor(db)
			}
			monitor.networkScan(network.Name).retryAt = time.Time{}
			monitor.scanNetworkDeposits(t.Context(), network)
			if next := nextScanBlock(t, db, network); next > head && head < last {
				chain.mu.Lock()
				head = min(head+1+random.Int64N(2_500), last)
				chain.finalized = head
				chain.mu.Unlock()
			}
		}
		sort.Strings(want)
		if got := recordedDeposits(t, db, network); strings.Join(got, "; ") != strings.Join(want, "; ") {
			t.Fatalf("seed %d (state %d, %d addresses):\n got %q\nwant %q", seed, chain.stateBlocks, len(addresses), got, want)
		}
	}
}

// Reading the state of many addresses must not cost more than the blocks it
// replaces, and an endpoint that refuses such reads for their rate must not
// stop the scan.
func TestDepositScanWithManyAddresses_RealPG(t *testing.T) {
	addresses := make([]string, 300)
	for index := range addresses {
		addresses[index] = addressNumber(index)
	}
	t.Run("few blocks", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		const head = int64(1_200)
		chain := newFakeChain(head)
		network := configureQuorumEndpoints(t, chain.serve(t))
		issueAddresses(t, db, network, chain, 1_100, addresses...)
		chain.transfer(1_150, scanPayer, addresses[200], 5)
		monitor := newScanMonitor(db)
		if err := monitor.scanRPCNetworkBlocks(t.Context(), network); err != nil {
			t.Fatal(err)
		}
		wantDeposits(t, db, network, "ETH 1150 "+addresses[200][40:]+" 5")
		if got := chain.callCount("eth_getBalance"); got != 0 {
			t.Errorf("%d balances read for 101 blocks", got)
		}
	})
	t.Run("state reads rate limited", func(t *testing.T) {
		db := startPurserUsageRealPG(t)
		const head = int64(3_000)
		chain := newFakeChain(head)
		network := configureQuorumEndpoints(t, chain.serve(t))
		issueAddresses(t, db, network, chain, 1_000, addresses...)
		chain.transfer(2_900, scanPayer, addresses[7], 5)
		chain.intercept = func(writer http.ResponseWriter, body string) bool {
			if !strings.Contains(body, "eth_getBalance") {
				return false
			}
			writer.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		monitor := newScanMonitor(db)
		for range 4 {
			monitor.networkScan(network.Name).retryAt = time.Time{}
			monitor.scanNetworkDeposits(t.Context(), network)
		}
		if got := nextScanBlock(t, db, network); got != head+1 {
			t.Fatalf("cursor at %d, want %d; last error %q", got, head+1, lastScanError(t, db, network))
		}
		if got := len(recordedDeposits(t, db, network)); got != 1 {
			t.Fatalf("%d deposits, want one", got)
		}
	})
}

// Some endpoints answer null instead of an error for state they do not keep.
func TestDepositScanReadsBlocksWhereStateIsNull_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	const head = int64(2_000)
	chain := newFakeChain(head)
	network := configureQuorumEndpoints(t, chain.serve(t))
	address := addressNumber(0)
	chain.transfer(1_300, scanPayer, address, 5)
	issueAddresses(t, db, network, chain, 1_000, address)
	chain.intercept = func(writer http.ResponseWriter, body string) bool {
		if !strings.Contains(body, "eth_getBalance") || strings.Contains(body, fmt.Sprintf("0x%x", head)) {
			return false
		}
		_, _ = io.WriteString(writer, `[{"id":1,"result":{"number":"0x1","hash":"0x1"}},{"id":2,"result":null},{"id":3,"result":null}]`)
		return true
	}
	scanToHead(t, db, newScanMonitor(db), network, head, 1)
	wantDeposits(t, db, network, "ETH 1300 00 5")
}

// The floor kept in memory belongs to the block the cursor stood on. Another
// replica can rewind the cursor and scan a different history to the same number.
func TestDepositScanDropsAFloorOfAnotherHistory_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	chain := newFakeChain(2_000)
	network := configureQuorumEndpoints(t, chain.serve(t))
	address := addressNumber(0)
	issueAddresses(t, db, network, chain, 1_000, address)
	monitor := newScanMonitor(db)
	scan := monitor.networkScan(network.Name)
	addresses := map[string]struct{}{address: {}}
	floorBalance := func(next int64, hash string) string {
		t.Helper()
		if err := monitor.loadNativeFloor(t.Context(), network.Name, scan, next, hash, addresses); err != nil {
			t.Fatal(err)
		}
		return scan.floor.states[address].balance.String()
	}
	scan.floor = &nativeFloor{next: 1_000, lastHash: "0xaa", states: map[string]nativeBalanceState{address: {balance: big.NewInt(7)}}}
	if got := floorBalance(1_000, "0xaa"); got != "7" {
		t.Errorf("floor on its own block = %s, want the kept 7", got)
	}
	for _, position := range []struct {
		next int64
		hash string
	}{{1_000, "0xbb"}, {1_001, "0xaa"}, {1_000, ""}} {
		scan.floor = &nativeFloor{next: 1_000, lastHash: "0xaa", states: map[string]nativeBalanceState{address: {balance: big.NewInt(7)}}}
		if got := floorBalance(position.next, position.hash); got != "0" {
			t.Errorf("floor at %d %q = %s, want the recorded 0", position.next, position.hash, got)
		}
	}
}
