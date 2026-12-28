package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// cryptoNativeBalanceChecksPerTick bounds the deposit addresses whose native
// balance one scanner tick reconciles per network; addresses never checked go
// first, then the longest unchecked.
const cryptoNativeBalanceChecksPerTick = 25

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
	rows, err := queries.ListCryptoNativeBalanceTargets(ctx, purserdb.ListCryptoNativeBalanceTargetsParams{
		Network: network.Name, RowLimit: cryptoNativeBalanceChecksPerTick,
	})
	if err != nil {
		return fmt.Errorf("load deposit addresses: %w", err)
	}
	targets := make([]nativeBalanceTarget, 0, len(rows))
	for _, row := range rows {
		target := nativeBalanceTarget{walletID: row.WalletID, address: row.Address, balance: new(big.Int), block: -1}
		if row.BlockNumber.Valid {
			if row.BlockNumber.Int64 >= block {
				continue
			}
			if _, ok := target.balance.SetString(row.BalanceBaseUnits, 10); !ok {
				return fmt.Errorf("balance check for %s has unreadable balance %q", row.Address, row.BalanceBaseUnits)
			}
			target.block, target.nonce = row.BlockNumber.Int64, row.Nonce.Int64
		}
		targets = append(targets, target)
	}
	for _, target := range targets {
		if err := cm.reconcileNativeBalance(ctx, network, target, block, blockHash); err != nil {
			return fmt.Errorf("reconcile native balance of %s: %w", target.address, err)
		}
	}
	return nil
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

// noteNativeBalanceResult counts every failed balance reconciliation in the
// scanner error metric under stage native_balance, and logs a network's
// failure only when its reason changes, plus once on recovery. A failed check
// records nothing and is retried on the next tick.
func (cm *CryptoMonitor) noteNativeBalanceResult(network string, err error) {
	if err == nil {
		cm.mu.Lock()
		_, failing := cm.nativeBalanceFailures[network]
		delete(cm.nativeBalanceFailures, network)
		cm.mu.Unlock()
		if failing {
			cm.logger.WithField("network", network).Info("Crypto native balance check recovered")
		}
		return
	}
	reason := cryptoScannerErrorReason(err)
	if cm.metrics != nil && cm.metrics.CryptoScannerErrors != nil {
		cm.metrics.CryptoScannerErrors.WithLabelValues(network, "native_balance", reason).Inc()
	}
	cm.mu.Lock()
	previous, failing := cm.nativeBalanceFailures[network]
	if cm.nativeBalanceFailures == nil {
		cm.nativeBalanceFailures = map[string]string{}
	}
	cm.nativeBalanceFailures[network] = reason
	cm.mu.Unlock()
	if failing && previous == reason {
		return
	}
	cm.logger.WithError(err).WithFields(logging.Fields{"network": network, "reason": reason}).Warn("Crypto native balance check failed")
}
