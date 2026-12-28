package handlers

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const nativeBalanceWalletID = "00000000-0000-0000-0000-0000000000a1"

// expectCaughtUpScan mocks one scanner tick whose cursor already covers the
// finalized head 110.
func expectCaughtUpScan(mock sqlmock.Sqlmock, chain *fakeChain, network string) {
	mock.ExpectQuery("FROM purser.crypto_deposit_events").WithArgs(network, int32(cryptoCanonicalityBatchSize)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "block_number", "block_hash"}))
	mock.ExpectQuery("FROM purser.crypto_scan_cursors").WithArgs(network).
		WillReturnRows(sqlmock.NewRows([]string{"next_block", "last_scanned_block", "last_scanned_block_hash"}).
			AddRow(int64(111), int64(110), chain.blockHash(110)))
	mock.ExpectExec("UPDATE purser.crypto_scan_cursors").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("FROM purser.crypto_scan_cursors").WithArgs(network).
		WillReturnRows(sqlmock.NewRows([]string{"next_block", "last_scanned_block", "last_scanned_block_hash"}).
			AddRow(int64(111), int64(110), chain.blockHash(110)))
}

var nativeBalanceTargetColumns = []string{"wallet_id", "address", "block_number", "balance_base_units", "nonce", "checked_at"}

// Native ETH that reached a deposit address through a contract's internal call
// leaves no transaction to the address and no log, so the block scan cannot see
// it. The scanner's balance check finds the unexplained rise and records it as
// a deposit that waits for operator review; it never credits it.
func TestScannerRecordsUnexplainedNativeBalanceRiseForReview(t *testing.T) {
	chain := newFakeChain(110)
	network := configureQuorumEndpoints(t, chain.serve(t))
	chain.balances[quorumTestAddress] = big.NewInt(5_000)

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCaughtUpScan(mock, chain, network.Name)
	mock.ExpectQuery("FROM purser.crypto_native_balance_checks").WithArgs(network.Name, int32(cryptoNativeBalanceChecksPerTick)).
		WillReturnRows(sqlmock.NewRows(nativeBalanceTargetColumns).AddRow(nativeBalanceWalletID, quorumTestAddress, nil, "", nil, nil))
	mock.ExpectQuery("SUM\\(amount_base_units\\)").WithArgs(network.Name, quorumTestAddress, int64(-1), int64(110)).
		WillReturnRows(sqlmock.NewRows([]string{"amount"}).AddRow("1000"))
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO purser.crypto_deposit_events").
		WithArgs(network.Name, fmt.Sprintf("balance:%s:110", quorumTestAddress), int64(110), chain.blockHash(110),
			quorumTestAddress, "4000", nativeBalanceWalletID, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO purser.crypto_native_balance_checks").
		WithArgs(network.Name, quorumTestAddress, nativeBalanceWalletID, int64(110), chain.blockHash(110), "5000", int64(0)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	logger, _ := logtest.NewNullLogger()
	monitor := &CryptoMonitor{db: db, logger: logger, rpc: NewRPCClient()}
	if err := scanBlocksAndBalances(t, monitor, network); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a native balance rise without an observed transfer created no review record: %v", err)
	}
}

// Value an address sent out in its own sweep transactions explains a balance
// drop; only what remains above the sweeps and the recorded transfers is
// unexplained. Gas the sweeps paid lowers the balance further, so it can hide
// an unexplained amount up to that gas but never creates one.
func TestScannerNativeBalanceCheckAccountsForSweeps(t *testing.T) {
	for name, test := range map[string]struct {
		balance int64
		review  string
	}{
		"sweep explains the drop":                  {balance: 300},
		"sweep plus an internal transfer of 1_900": {balance: 2_300, review: "1900"},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newFakeChain(110)
			network := configureQuorumEndpoints(t, chain.serve(t))
			chain.balances[quorumTestAddress] = big.NewInt(test.balance)
			chain.nonces[quorumTestAddress] = 1

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			expectCaughtUpScan(mock, chain, network.Name)
			mock.ExpectQuery("FROM purser.crypto_native_balance_checks").WithArgs(network.Name, int32(cryptoNativeBalanceChecksPerTick)).
				WillReturnRows(sqlmock.NewRows(nativeBalanceTargetColumns).
					AddRow(nativeBalanceWalletID, quorumTestAddress, int64(100), "4000", int64(0), nil))
			mock.ExpectQuery("SUM\\(amount_base_units\\)").WithArgs(network.Name, quorumTestAddress, int64(100), int64(110)).
				WillReturnRows(sqlmock.NewRows([]string{"amount"}).AddRow("0"))
			mock.ExpectQuery("FROM purser.crypto_sweep_items").WithArgs(network.Name, quorumTestAddress, int64(0), int64(1)).
				WillReturnRows(sqlmock.NewRows([]string{"amount"}).AddRow("3600"))
			mock.ExpectBegin()
			if test.review != "" {
				mock.ExpectExec("INSERT INTO purser.crypto_deposit_events").
					WithArgs(network.Name, fmt.Sprintf("balance:%s:110", quorumTestAddress), int64(110), chain.blockHash(110),
						quorumTestAddress, test.review, nativeBalanceWalletID, sqlmock.AnyArg()).
					WillReturnResult(sqlmock.NewResult(0, 1))
			}
			mock.ExpectExec("INSERT INTO purser.crypto_native_balance_checks").
				WithArgs(network.Name, quorumTestAddress, nativeBalanceWalletID, int64(110), chain.blockHash(110), fmt.Sprint(test.balance), int64(1)).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()

			logger, _ := logtest.NewNullLogger()
			monitor := &CryptoMonitor{db: db, logger: logger, rpc: NewRPCClient()}
			if err := scanBlocksAndBalances(t, monitor, network); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Balance reads go through the endpoint quorum: when the endpoints disagree on
// an address's balance nothing is recorded and the check is retried later.
func TestScannerNativeBalanceCheckNeedsQuorum(t *testing.T) {
	first, second := newFakeChain(110), newFakeChain(110)
	network := configureQuorumEndpoints(t, first.serve(t), second.serve(t))
	first.balances[quorumTestAddress] = big.NewInt(5_000)

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCaughtUpScan(mock, first, network.Name)
	mock.ExpectQuery("FROM purser.crypto_native_balance_checks").WithArgs(network.Name, int32(cryptoNativeBalanceChecksPerTick)).
		WillReturnRows(sqlmock.NewRows(nativeBalanceTargetColumns).AddRow(nativeBalanceWalletID, quorumTestAddress, nil, "", nil, nil))

	logger, hook := logtest.NewNullLogger()
	monitor := &CryptoMonitor{db: db, logger: logger, rpc: NewRPCClient()}
	if err := scanBlocksAndBalances(t, monitor, network); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if got := logMessages(hook, logrus.WarnLevel, "Crypto native balance check failed"); got != 1 {
		t.Fatalf("balance check failure warnings = %d, want one", got)
	}
	if entry := hook.LastEntry(); entry == nil || entry.Data["reason"] != "quorum" {
		t.Fatalf("last log entry = %+v, want a quorum failure", entry)
	}
}

// scanBlocksAndBalances runs the two chain reads of one scanner tick.
func scanBlocksAndBalances(t *testing.T, monitor *CryptoMonitor, network NetworkConfig) error {
	t.Helper()
	if err := monitor.scanRPCNetworkBlocks(t.Context(), network); err != nil {
		return err
	}
	monitor.noteNativeBalanceResult(network.Name, monitor.reconcileNativeBalances(t.Context(), network))
	return nil
}
