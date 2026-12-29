//go:build schema_verify

package handlers

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const recheckHead = int64(1_000_000)

// recheckFixture is a network at its finalized head whose tenant has credited deposits.
type recheckFixture struct {
	db      *sql.DB
	network NetworkConfig
	tenant  string
	monitor *CryptoMonitor
	errors  *prometheus.CounterVec
	logs    *logtest.Hook
}

func newRecheckFixture(t *testing.T, chains ...*fakeChain) *recheckFixture {
	t.Helper()
	db := startPurserUsageRealPG(t)
	urls := make([]string, len(chains))
	for index, chain := range chains {
		urls[index] = chain.serve(t)
	}
	network := configureQuorumEndpoints(t, urls...)
	issueAddresses(t, db, network, chains[0], recheckHead-9, addressNumber(0))
	fixture := &recheckFixture{db: db, network: network, monitor: newScanMonitor(db)}
	if err := db.QueryRowContext(t.Context(), `SELECT tenant_id::text FROM purser.crypto_wallets LIMIT 1`).Scan(&fixture.tenant); err != nil {
		t.Fatal(err)
	}
	fixture.errors = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "errors"}, []string{"network", "stage", "reason"})
	fixture.monitor.metrics = &PurserMetrics{CryptoScannerErrors: fixture.errors}
	fixture.monitor.logger, fixture.logs = logtest.NewNullLogger()
	return fixture
}

func (f *recheckFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// credited records a credited 100-cent deposit in the block. credited and
// checked are how long ago it was, as intervals; checked "" means never.
func (f *recheckFixture) credited(t *testing.T, block int64, hash, credited, checked string) string {
	t.Helper()
	walletID, eventID := uuid.NewString(), uuid.NewString()
	f.exec(t, `INSERT INTO purser.crypto_wallets (
			id, tenant_id, purpose, expected_amount_cents, asset, network, wallet_address,
			derivation_index, derivation_xpub, status, expires_at, expected_amount_base_units,
			quoted_price_usd, quoted_at, quote_source, credited_amount_cents, credited_amount_currency, tax_document_kind, tax_profile_snapshot,
			original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date
		) SELECT $1, $2, 'prepaid', 100, 'USDC', $3, $4, COALESCE(MAX(derivation_index), 0) + 1, 'xpub-range', 'completed', NOW(), 1000000,
			1, NOW(), 'one_to_one', 100, 'EUR', 'simplified', '{}', 100, 'EUR', 100, 1, 'identity', CURRENT_DATE FROM purser.crypto_wallets`,
		walletID, f.tenant, f.network.Name, "0x"+strings.ReplaceAll(walletID, "-", "")+"00000000")
	f.exec(t, `INSERT INTO purser.balance_transactions (tenant_id, amount_cents, balance_after_cents, transaction_type, reference_id, reference_type)
		VALUES ($1, 100, 100, 'topup', $2, 'crypto_payment')`, f.tenant, walletID)
	f.exec(t, `INSERT INTO purser.crypto_deposit_events (id, network, asset, tx_hash, log_index, block_number, block_hash, to_address,
			amount_base_units, status, wallet_id, allocated_at, last_canonical_checked_at)
		VALUES ($1, $2, 'USDC', $3, 0, $4, $5, $6, 1000000, 'allocated', $7, NOW() - $8::interval, NOW() - NULLIF($9, '')::interval)`,
		eventID, f.network.Name, "0x"+strings.ReplaceAll(eventID, "-", "")+strings.Repeat("0", 32), block, hash,
		"0x"+strings.ReplaceAll(walletID, "-", "")+"00000000", walletID, credited, checked)
	return eventID
}

func (f *recheckFixture) tick(t *testing.T) { f.monitor.scanNetworkDeposits(t.Context(), f.network) }

// retryNow ends the waits that failed rechecks started.
func (f *recheckFixture) retryNow() {
	scan := f.monitor.networkScan(f.network.Name)
	scan.recheckWait, scan.balanceWait = rateBackoff{}, rateBackoff{}
	for _, left := range []postponed{scan.unread, scan.failedBalances} {
		for key := range left {
			left[key] = time.Time{}
		}
	}
}

func (f *recheckFixture) count(t *testing.T, where string, args ...any) (count int) {
	t.Helper()
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM purser.crypto_deposit_events WHERE `+where, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (f *recheckFixture) logged(level logrus.Level, message string) int {
	return logMessages(f.logs, level, message)
}

const justChecked = "last_canonical_checked_at > NOW() - INTERVAL '1 minute'"

// answerHeaders replaces the answer to every header request for a block for
// which refuse returns an error object or null.
func answerHeaders(chain *fakeChain, refuse func(block int64) (json.RawMessage, bool)) func(http.ResponseWriter, string) bool {
	return func(writer http.ResponseWriter, body string) bool {
		type call struct {
			ID     int               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		var calls []call
		batch := strings.HasPrefix(body, "[")
		if batch {
			_ = json.Unmarshal([]byte(body), &calls)
		} else {
			calls = make([]call, 1)
			_ = json.Unmarshal([]byte(body), &calls[0])
		}
		answers := make([]map[string]any, 0, len(calls))
		replaced := false
		for _, call := range calls {
			var tag string
			if call.Method == "eth_getBlockByNumber" {
				_ = json.Unmarshal(call.Params[0], &tag)
			}
			if answer, ok := refuse(parseHexInt64(tag)); strings.HasPrefix(tag, "0x") && ok {
				replaced = true
				key := "error"
				if string(answer) == "null" {
					key = "result"
				}
				answers = append(answers, map[string]any{"jsonrpc": "2.0", "id": call.ID, key: answer})
				continue
			}
			answers = append(answers, chain.respond(call.ID, call.Method, call.Params))
		}
		if !replaced {
			return false
		}
		if batch {
			_ = json.NewEncoder(writer).Encode(answers)
		} else {
			_ = json.NewEncoder(writer).Encode(answers[0])
		}
		return true
	}
}

func below(block int64, answer string) func(int64) (json.RawMessage, bool) {
	return func(number int64) (json.RawMessage, bool) { return json.RawMessage(answer), number < block }
}

const oldBlockRefused = `{"code":-32000,"message":"header not found"}`

// The recheck of credited deposits runs behind the scan: when it cannot read a
// block, the scan still reaches the head, credits, stays ready, and goes on.
func TestDepositRecheckNeverStopsTheScan_RealPG(t *testing.T) {
	for name, answer := range map[string]string{
		"block refused":         oldBlockRefused,
		"block unavailable":     `null`,
		"request rate exceeded": `{"code":429,"message":"Too Many Requests"}`,
	} {
		t.Run(name, func(t *testing.T) {
			chain := newFakeChain(recheckHead)
			f := newRecheckFixture(t, chain)
			f.credited(t, 50, chain.blockHash(50), "1 hour", "")
			chain.intercept = answerHeaders(chain, below(1_000, answer))
			for step := range int64(3) {
				chain.mu.Lock()
				chain.finalized = recheckHead + 10*step
				chain.mu.Unlock()
				f.tick(t)
				if got := nextScanBlock(t, f.db, f.network); got != recheckHead+10*step+1 {
					t.Fatalf("tick %d: cursor at %d, want %d; last error %q", step+1, got, recheckHead+10*step+1, lastScanError(t, f.db, f.network))
				}
				if got := lastScanError(t, f.db, f.network); got != "" {
					t.Fatalf("tick %d: the recheck wrote the cursor's error %q", step+1, got)
				}
			}
			if got := f.count(t, "status = 'allocated' AND canonical AND last_canonical_checked_at IS NULL"); got != 1 {
				t.Errorf("%d unread deposits still credited and unchecked, want one", got)
			}
			if got := testutil.CollectAndCount(f.errors); got != 1 {
				t.Errorf("%d kinds of errors counted, want only the recheck's", got)
			}
			if got := f.logged(logrus.WarnLevel, "Crypto deposit recheck failed"); got != 1 {
				t.Errorf("recheck failure logged %d times, want once", got)
			}

			chain.mu.Lock()
			chain.intercept = nil
			chain.mu.Unlock()
			for range 2 {
				f.retryNow()
				f.tick(t)
			}
			if got := f.count(t, justChecked); got != 1 {
				t.Errorf("%d deposits checked after the endpoint recovered, want one", got)
			}
			if got := f.logged(logrus.InfoLevel, "Crypto deposit recheck recovered"); got != 1 {
				t.Errorf("recovery logged %d times, want once", got)
			}
		})
	}
}

// Blocks an endpoint does not serve must not take the place of the ones it does.
func TestDepositRecheckPassesUnreadableBlocks_RealPG(t *testing.T) {
	for name, answer := range map[string]string{"refused": oldBlockRefused, "unavailable": "null"} {
		t.Run(name, func(t *testing.T) {
			chain := newFakeChain(recheckHead)
			f := newRecheckFixture(t, chain)
			for block := int64(400); block < 650; block++ {
				f.credited(t, block, chain.blockHash(block), "1 hour", "")
			}
			readable := func(block int64) bool { return block < 420 || block == 640 }
			chain.intercept = answerHeaders(chain, func(block int64) (json.RawMessage, bool) {
				return json.RawMessage(answer), block < 650 && !readable(block)
			})
			for range 3 {
				f.tick(t)
			}
			if got := f.count(t, justChecked); got != 21 {
				t.Fatalf("%d deposits checked, want the 21 in readable blocks", got)
			}
			if got := f.count(t, "status <> 'allocated'"); got != 0 {
				t.Fatalf("%d deposits reversed", got)
			}
			requests := chain.callCount("eth_getBlockByNumber")
			f.tick(t)
			if got := chain.callCount("eth_getBlockByNumber") - requests; got > 5 {
				t.Errorf("%d headers asked again right after they were refused", got)
			}
			if got := f.logged(logrus.InfoLevel, "Crypto deposit recheck recovered"); got != 0 {
				t.Errorf("recovery logged while blocks are still unreadable")
			}
		})
	}
	t.Run("endpoint refuses the whole request", func(t *testing.T) {
		chain := newFakeChain(recheckHead)
		f := newRecheckFixture(t, chain)
		for block := int64(400); block < 440; block++ {
			f.credited(t, block, chain.blockHash(block), "1 hour", "")
		}
		chain.intercept = func(writer http.ResponseWriter, body string) bool {
			for block := 405; block < 440; block++ {
				if strings.Contains(body, fmt.Sprintf(`"0x%x"`, block)) {
					writer.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Archive requests require a personal token"}}`)
					return true
				}
			}
			return false
		}
		f.tick(t)
		if got := f.count(t, justChecked); got != 5 {
			t.Fatalf("%d deposits checked, want the 5 in readable blocks", got)
		}
	})
}

// A rate limit ends the recheck and pauses only the recheck. The same holds for
// the native balance check: what runs behind the scan never makes it wait.
func TestChecksBehindTheScanWaitOnTheirOwn_RealPG(t *testing.T) {
	limited := func(writer http.ResponseWriter) {
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(writer, `{"error":{"code":429,"message":"Too Many Requests"}}`)
	}
	advance := func(t *testing.T, chain *fakeChain, f *recheckFixture) {
		t.Helper()
		for step := range int64(3) {
			chain.mu.Lock()
			chain.finalized = recheckHead + 10*step
			chain.mu.Unlock()
			f.tick(t)
			if got := nextScanBlock(t, f.db, f.network); got != recheckHead+10*step+1 {
				t.Fatalf("tick %d: cursor at %d, want %d", step+1, got, recheckHead+10*step+1)
			}
		}
	}
	t.Run("recheck", func(t *testing.T) {
		chain := newFakeChain(recheckHead)
		f := newRecheckFixture(t, chain)
		for block := int64(400); block < 500; block++ {
			f.credited(t, block, chain.blockHash(block), "1 hour", "")
		}
		asked := 0
		chain.intercept = func(writer http.ResponseWriter, body string) bool {
			for block := 400; block < 500; block++ {
				if strings.Contains(body, fmt.Sprintf(`"0x%x"`, block)) {
					asked++
					limited(writer)
					return true
				}
			}
			return false
		}
		advance(t, chain, f)
		if asked != 1 {
			t.Errorf("%d recheck requests in three ticks after a rate limit, want one", asked)
		}
		if got := testutil.ToFloat64(f.errors.WithLabelValues(f.network.Name, "canonicality", "rate_limited")); got != 1 {
			t.Errorf("rate limit counted %v times under canonicality, want once", got)
		}
	})
	t.Run("native balance check", func(t *testing.T) {
		chain := newFakeChain(recheckHead)
		f := newRecheckFixture(t, chain)
		asked := 0
		chain.intercept = func(writer http.ResponseWriter, body string) bool {
			// The check reads one address without the block header the scan asks along.
			if !strings.Contains(body, "eth_getBalance") || strings.Contains(body, "eth_getBlockByNumber") {
				return false
			}
			asked++
			limited(writer)
			return true
		}
		advance(t, chain, f)
		if asked != 1 {
			t.Errorf("%d balance checks in three ticks after a rate limit, want one", asked)
		}
	})
}

// balanceChecks adds addresses whose last balance check was that long ago; the
// check asks for the longest unchecked first.
func (f *recheckFixture) balanceChecks(t *testing.T, first, count int, nonce int64, ago string) {
	t.Helper()
	for number := first; number < first+count; number++ {
		f.exec(t, `INSERT INTO purser.crypto_native_balance_checks
				(network, address, wallet_id, block_number, block_hash, balance_base_units, nonce, checked_at)
			VALUES ($1, $2, $3, 50, '0x50', 0, $4, NOW() - $5::interval)`,
			f.network.Name, addressNumber(number), uuid.NewString(), nonce, ago)
	}
}

func (f *recheckFixture) balancesChecked(t *testing.T) (count int) {
	t.Helper()
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM purser.crypto_native_balance_checks
		WHERE checked_at > NOW() - INTERVAL '1 minute'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// interceptBalanceChecks calls answer for every request of the native balance
// check, which reads one address without the block header the scan asks along.
func interceptBalanceChecks(answer func(writer http.ResponseWriter, address int) bool) func(http.ResponseWriter, string) bool {
	return func(writer http.ResponseWriter, body string) bool {
		if !strings.Contains(body, "eth_getBalance") || strings.Contains(body, "eth_getBlockByNumber") {
			return false
		}
		for number := range 100 {
			if strings.Contains(body, addressNumber(number)) {
				return answer(writer, number)
			}
		}
		return false
	}
}

// Addresses whose check fails must not take the place of the others, and are
// not asked for again on every tick.
func TestNativeBalanceCheckPassesFailingAddresses_RealPG(t *testing.T) {
	const failing, healthy = 30, 40
	for name, nonce := range map[string]int64{"state refused": 0, "nonce below the recorded one": 5} {
		t.Run(name, func(t *testing.T) {
			chain := newFakeChain(recheckHead)
			f := newRecheckFixture(t, chain)
			f.balanceChecks(t, 1, failing, nonce, "2 days")
			f.balanceChecks(t, 1+failing, healthy, 0, "1 day")
			asked := 0
			chain.intercept = interceptBalanceChecks(func(writer http.ResponseWriter, address int) bool {
				if address < 1 || address > failing {
					return false
				}
				asked++
				if nonce == 0 {
					_, _ = io.WriteString(writer, `[{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"state is not available"}},{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"state is not available"}}]`)
				}
				return nonce == 0
			})
			for range 4 {
				f.tick(t)
			}
			// The tenant's own address was never checked before.
			if got := f.balancesChecked(t); got != healthy+1 {
				t.Errorf("%d addresses checked in four ticks, want the %d that can be", got, healthy+1)
			}
			if asked != failing {
				t.Errorf("failing addresses asked %d times in four ticks, want each of the %d once", asked, failing)
			}
			if got := f.logged(logrus.InfoLevel, "Crypto native balance check recovered"); got != 0 {
				t.Errorf("recovery logged while addresses still fail")
			}
			if got := f.logged(logrus.WarnLevel, "Crypto native balance check failed"); got != 1 {
				t.Errorf("failure logged %d times, want once", got)
			}

			chain.mu.Lock()
			chain.intercept = nil
			for number := 1; number <= failing; number++ {
				chain.nonces[addressNumber(number)] = nonce
			}
			chain.finalized += 10
			chain.mu.Unlock()
			for range 4 {
				f.retryNow()
				f.tick(t)
			}
			if got := f.balancesChecked(t); got != 1+failing+healthy {
				t.Errorf("%d addresses checked after the failures ended, want all %d", got, 1+failing+healthy)
			}
			if got := f.logged(logrus.InfoLevel, "Crypto native balance check recovered"); got != 1 {
				t.Errorf("recovery logged %d times, want once", got)
			}
		})
	}
	t.Run("rate limit ends the pass", func(t *testing.T) {
		chain := newFakeChain(recheckHead)
		f := newRecheckFixture(t, chain)
		f.balanceChecks(t, 1, 10, 0, "2 days")
		asked := 0
		chain.intercept = interceptBalanceChecks(func(writer http.ResponseWriter, _ int) bool {
			asked++
			if asked != 4 {
				return false
			}
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(writer, `{"error":{"code":429,"message":"Too Many Requests"}}`)
			return true
		})
		f.tick(t)
		if got := f.balancesChecked(t); asked != 4 || got != 3 {
			t.Errorf("%d addresses asked and %d checked, want the pass to end at the fourth", asked, got)
		}
		// The wait is the network's; no address is put off for the refusal.
		f.monitor.networkScan(f.network.Name).balanceWait = rateBackoff{}
		f.tick(t)
		if got := f.balancesChecked(t); got != 11 {
			t.Errorf("%d addresses checked after the wait, want all 11", got)
		}
	})
}

// A deposit is checked at once after its credit, every 10 minutes on its first
// day, and daily after that.
func TestDepositRecheckSchedule_RealPG(t *testing.T) {
	chain := newFakeChain(recheckHead)
	f := newRecheckFixture(t, chain)
	block := int64(400)
	due := map[string]bool{}
	for _, deposit := range []struct {
		credited, checked string
		due               bool
	}{
		{"1 minute", "", true},
		{"40 days", "", true},
		{"23 hours", "11 minutes", true},
		{"23 hours", "9 minutes", false},
		{"25 hours", "11 minutes", false},
		{"40 days", "23 hours", false},
		{"40 days", "25 hours", true},
	} {
		block++
		due[f.credited(t, block, chain.blockHash(block), deposit.credited, deposit.checked)] = deposit.due
	}
	f.tick(t)
	for id, want := range due {
		if got := f.count(t, "id = $1 AND "+justChecked, id) == 1; got != want {
			var state string
			_ = f.db.QueryRowContext(t.Context(), `SELECT 'credited ' || (NOW() - allocated_at) FROM purser.crypto_deposit_events WHERE id = $1`, id).Scan(&state)
			t.Errorf("deposit %s: checked = %t, want %t", state, got, want)
		}
	}
	requests := chain.requestCount()
	f.tick(t)
	if got := chain.requestCount() - requests; got > 4 {
		t.Errorf("%d requests in a tick with nothing due", got)
	}
}

func TestDepositRecheckReadsHeadersInBatches_RealPG(t *testing.T) {
	chain := newFakeChain(recheckHead)
	f := newRecheckFixture(t, chain)
	for block := int64(400); block < 500; block++ {
		f.credited(t, block, chain.blockHash(block), "1 hour", "")
	}
	f.tick(t)
	if got := f.count(t, justChecked); got != 100 {
		t.Fatalf("%d of 100 deposits checked", got)
	}
	if got := chain.requestCount(); got > 20 {
		t.Errorf("%d requests to scan ten blocks and check 100 deposits", got)
	}
}

// A credit is only taken back when a quorum of the endpoints agrees on another
// hash for its block. An unread block, or endpoints that contradict each other,
// leave it alone, and do not stand in the way of a reversal that is due.
func TestDepositRecheckReversesOnlyOnAQuorum_RealPG(t *testing.T) {
	const gone, kept = int64(500), int64(501)
	for name, tc := range map[string]struct {
		answers  []string // per endpoint, for the deposit's block; "" is the recorded hash
		reversed bool
	}{
		"one endpoint, same hash":                    {answers: []string{""}},
		"one endpoint, block unavailable":            {answers: []string{"null"}},
		"one endpoint, block refused":                {answers: []string{oldBlockRefused}},
		"one endpoint, other hash":                   {answers: []string{"other"}, reversed: true},
		"two endpoints, one with another hash":       {answers: []string{"", "other"}},
		"two endpoints, another hash and no answer":  {answers: []string{"other", "null"}},
		"three endpoints, all unavailable":           {answers: []string{"null", "null", oldBlockRefused}},
		"three endpoints, another hash, two silent":  {answers: []string{"other", "null", oldBlockRefused}},
		"three endpoints, two with another hash":     {answers: []string{"other", "", "other"}, reversed: true},
		"three endpoints, two others, one no answer": {answers: []string{"null", "other", "other"}, reversed: true},
	} {
		t.Run(name, func(t *testing.T) {
			chains := make([]*fakeChain, len(tc.answers))
			for index := range chains {
				chains[index] = newFakeChain(recheckHead)
			}
			f := newRecheckFixture(t, chains...)
			id := f.credited(t, gone, chains[0].blockHash(gone), "1 hour", "")
			f.credited(t, kept, chains[0].blockHash(kept), "1 hour", "")
			for index, answer := range tc.answers {
				if answer == "" {
					continue
				}
				chain := chains[index]
				if answer == "other" {
					chain.otherHashes = map[int64]string{gone: "0x" + strings.Repeat("e", 64)}
					continue
				}
				chain.intercept = answerHeaders(chain, func(block int64) (json.RawMessage, bool) { return json.RawMessage(answer), block == gone })
			}
			f.tick(t)
			want := 0
			if tc.reversed {
				want = 1
			}
			if got := f.count(t, "id = $1 AND status = 'reorged' AND NOT canonical", id); got != want {
				t.Errorf("deposit reversed %d times, want %d", got, want)
			}
			var balance int64
			if err := f.db.QueryRowContext(t.Context(), `SELECT balance_cents FROM purser.prepaid_balances WHERE tenant_id = $1`, f.tenant).Scan(&balance); err != nil {
				t.Fatal(err)
			}
			if balance != -100*int64(want) {
				t.Errorf("balance = %d after %d reversals of 100", balance, want)
			}
			if got := f.count(t, fmt.Sprintf("block_number = %d AND status = 'allocated' AND ", kept)+justChecked); got != 1 {
				t.Errorf("the deposit in the next block was not checked")
			}
		})
	}
}
