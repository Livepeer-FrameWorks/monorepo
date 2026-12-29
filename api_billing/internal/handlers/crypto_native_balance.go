package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// cryptoNativeBalanceChecksPerTick bounds the deposit addresses whose native
// balance one scanner tick reconciles per network; addresses never checked go
// first, then the longest unchecked.
const cryptoNativeBalanceChecksPerTick = 25

// cryptoNativeBalanceRetry is when an address whose check failed is due again.
// Until then the check reads other addresses instead.
const cryptoNativeBalanceRetry = 10 * time.Minute

const cryptoNativeBalanceReviewReason = "native balance rose by an amount no observed transfer explains"

// nativeBalanceTarget is one due address with its last check; block is -1 and
// balance and nonce are zero for an address never checked.
type nativeBalanceTarget struct {
	walletID string
	address  string
	block    int64
	balance  *big.Int
	nonce    int64
}

type nativeBalanceState struct {
	balance *big.Int
	nonce   int64
}

// reconcileNativeBalances finds native ETH that reached a deposit address
// without a transaction to it or a log, such as a contract's internal call,
// which the block scan cannot observe. At the last block the scan cursor
// covered, it reads each address's balance and nonce through the endpoint
// quorum and explains the change since the address's previous check with the
// native transfers recorded for it and the value its own sweep transactions
// sent. An unexplained rise is recorded as a deposit event in review_required,
// which is never allocated automatically.
//
// Sweep gas is not recorded, so a window in which the address sent a sweep can
// hide an unexplained amount up to the gas that sweep paid; it never reports an
// amount that did not arrive.
//
// An address whose check fails keeps its last check. The pass goes on with the
// others and reports the failure at the end. A rate limit ends the pass.
func (cm *CryptoMonitor) reconcileNativeBalances(ctx context.Context, network NetworkConfig) error {
	queries := purserdb.New(cm.db)
	cursor, err := queries.GetCryptoScanCursor(ctx, network.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load scan cursor: %w", err)
	}
	if !cursor.LastScannedBlock.Valid || !cursor.LastScannedBlockHash.Valid {
		return nil
	}
	block, blockHash := cursor.LastScannedBlock.Int64, cursor.LastScannedBlockHash.String
	scan := cm.networkScan(network.Name)
	started := time.Now()
	rows, err := queries.ListCryptoNativeBalanceTargets(ctx, purserdb.ListCryptoNativeBalanceTargetsParams{
		Network: network.Name, SkipAddresses: scan.failedBalances.skip(started), RowLimit: cryptoNativeBalanceChecksPerTick,
	})
	if err != nil {
		return fmt.Errorf("load deposit addresses: %w", err)
	}
	var firstErr error
	failed := 0
	for _, row := range rows {
		if time.Since(started) >= cryptoCheckBudget {
			break
		}
		if row.BlockNumber.Valid && row.BlockNumber.Int64 >= block {
			continue
		}
		target, err := newNativeBalanceTarget(row)
		if err == nil {
			err = cm.reconcileNativeBalance(ctx, network, target, block, blockHash)
		}
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, limited := rateLimitOf(err); limited {
			return fmt.Errorf("native balance check stopped at %s after %d other failures: %w", row.Address, failed, err)
		}
		scan.failedBalances.add(row.Address, time.Now().Add(cryptoNativeBalanceRetry))
		failed++
		if firstErr == nil {
			firstErr = fmt.Errorf("reconcile native balance of %s: %w", row.Address, err)
		}
	}
	if firstErr != nil {
		return fmt.Errorf("%d of %d native balances not checked, first: %w", failed, len(rows), firstErr)
	}
	return nil
}

func newNativeBalanceTarget(row purserdb.ListCryptoNativeBalanceTargetsRow) (nativeBalanceTarget, error) {
	target := nativeBalanceTarget{walletID: row.WalletID, address: row.Address, balance: new(big.Int), block: -1}
	if !row.BlockNumber.Valid {
		return target, nil
	}
	if _, ok := target.balance.SetString(row.BalanceBaseUnits, 10); !ok {
		return target, fmt.Errorf("last check has unreadable balance %q", row.BalanceBaseUnits)
	}
	target.block, target.nonce = row.BlockNumber.Int64, row.Nonce.Int64
	return target, nil
}

func (cm *CryptoMonitor) reconcileNativeBalance(ctx context.Context, network NetworkConfig, target nativeBalanceTarget, block int64, blockHash string) error {
	state, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("native balance of %s at block %d", target.address, block),
		func(ctx context.Context, endpoint string) (nativeBalanceState, error) {
			return cm.endpointNativeState(ctx, endpoint, target.address, block)
		},
		func(state nativeBalanceState) string { return fmt.Sprintf("%s/%d", state.balance, state.nonce) })
	if err != nil {
		return err
	}
	if state.nonce < target.nonce {
		return fmt.Errorf("nonce %d at block %d is below the %d recorded at block %d", state.nonce, block, target.nonce, target.block)
	}
	queries := purserdb.New(cm.db)
	inflow, err := queries.SumCryptoNativeDepositsToAddress(ctx, purserdb.SumCryptoNativeDepositsToAddressParams{
		Network: network.Name, Address: target.address, AfterBlock: target.block, ThroughBlock: block,
	})
	if err != nil {
		return fmt.Errorf("sum recorded transfers: %w", err)
	}
	outflow := "0"
	if state.nonce > target.nonce {
		outflow, err = queries.SumCryptoNativeSweepsFromAddress(ctx, purserdb.SumCryptoNativeSweepsFromAddressParams{
			Network: network.Name, Address: target.address, FromNonce: target.nonce, ToNonce: state.nonce,
		})
		if err != nil {
			return fmt.Errorf("sum sweeps: %w", err)
		}
	}
	inflowWei, ok := new(big.Int).SetString(inflow, 10)
	if !ok {
		return fmt.Errorf("unreadable recorded transfer sum %q", inflow)
	}
	outflowWei, ok := new(big.Int).SetString(outflow, 10)
	if !ok {
		return fmt.Errorf("unreadable sweep sum %q", outflow)
	}
	unexplained := new(big.Int).Sub(state.balance, target.balance)
	unexplained.Sub(unexplained, inflowWei)
	unexplained.Add(unexplained, outflowWei)

	fields := logging.Fields{
		"network": network.Name, "address": target.address, "block": block,
		"balance_wei": state.balance.String(), "unexplained_wei": unexplained.String(),
	}
	err = database.WithRetryablePostgresTx(ctx, cm.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		if unexplained.Sign() > 0 {
			if insertErr := queries.InsertCryptoNativeBalanceReview(ctx, purserdb.InsertCryptoNativeBalanceReviewParams{
				Network: network.Name, TxHash: fmt.Sprintf("balance:%s:%d", target.address, block),
				BlockNumber: block, BlockHash: blockHash, ToAddress: target.address,
				AmountBaseUnits: unexplained.String(), WalletID: target.walletID,
				AllocationError: sql.NullString{String: cryptoNativeBalanceReviewReason, Valid: true},
			}); insertErr != nil {
				return insertErr
			}
		}
		return queries.UpsertCryptoNativeBalanceCheck(ctx, purserdb.UpsertCryptoNativeBalanceCheckParams{
			Network: network.Name, Address: target.address, WalletID: target.walletID,
			BlockNumber: sql.NullInt64{Int64: block, Valid: true}, BlockHash: sql.NullString{String: blockHash, Valid: true},
			BalanceBaseUnits: state.balance.String(), Nonce: sql.NullInt64{Int64: state.nonce, Valid: true},
		})
	})
	if err != nil {
		return fmt.Errorf("record balance check: %w", err)
	}
	switch {
	case unexplained.Sign() > 0:
		cm.logger.WithFields(fields).Warn("Crypto deposit address received native value no observed transfer explains; recorded for review")
	case unexplained.Sign() < 0 && state.nonce == target.nonce:
		cm.logger.WithFields(fields).Warn("Crypto deposit address holds less native value than its recorded transfers")
	}
	return nil
}

func (cm *CryptoMonitor) endpointNativeState(ctx context.Context, endpoint, address string, block int64) (nativeBalanceState, error) {
	var balanceHex, nonceHex string
	tag := fmt.Sprintf("0x%x", block)
	if err := cm.rpc.BatchCallEndpoint(ctx, endpoint, []RPCBatchCall{
		{Method: "eth_getBalance", Params: []any{address, tag}, Result: &balanceHex},
		{Method: "eth_getTransactionCount", Params: []any{address, tag}, Result: &nonceHex},
	}); err != nil {
		return nativeBalanceState{}, err
	}
	return parseNativeState(balanceHex, nonceHex)
}

func parseNativeState(balanceHex, nonceHex string) (nativeBalanceState, error) {
	balance, ok := new(big.Int).SetString(strings.TrimPrefix(balanceHex, "0x"), 16)
	if !ok || balance.Sign() < 0 {
		return nativeBalanceState{}, fmt.Errorf("RPC returned no usable balance %q", balanceHex)
	}
	nonce, ok := new(big.Int).SetString(strings.TrimPrefix(nonceHex, "0x"), 16)
	if !ok || !nonce.IsInt64() || nonce.Sign() < 0 {
		return nativeBalanceState{}, fmt.Errorf("RPC returned no usable nonce %q", nonceHex)
	}
	return nativeBalanceState{balance: balance, nonce: nonce.Int64()}, nil
}

// noteNativeBalanceResult notes the result of one balance reconciliation under
// stage native_balance. A failed check records nothing and is retried later.
func (cm *CryptoMonitor) noteNativeBalanceResult(network string, err error) {
	cm.noteCheckResult(network, "native_balance", "Crypto native balance check", err)
}
