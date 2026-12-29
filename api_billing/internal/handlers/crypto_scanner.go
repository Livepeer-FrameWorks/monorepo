//nolint:govet,errcheck // Scanner branches use local error scopes; review-state writes are best-effort after durable observation.
package handlers

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"
)

// cryptoScanBatchBlocks is how many full blocks one step reads when it cannot
// prove from account state that they hold no native transfer to a known address.
const cryptoScanBatchBlocks = int64(100)

// cryptoScanStepBlocks is the largest range one step commits when it needs no
// full blocks: the widest eth_getLogs range that common providers accept.
const cryptoScanStepBlocks = int64(10_000)

const cryptoScanTopicBatchSize = 100

// One tick scans a network until its cursor reaches the finalized head, up to
// 50 steps or 20 s. Arbitrum's finalized head advances in jumps of thousands
// of blocks when L1 finalizes a batch; the steps clear such a jump in one tick,
// and the time bound keeps a slow provider from delaying the credit of the
// deposits the tick already recorded.
const cryptoScanTickMaxBatches = int64(50)

const cryptoScanTickBudget = 20 * time.Second

// CryptoScannerMaxCatchUpAge is how long a network's cursor may go without
// reaching the finalized head before new crypto payments on it stop being
// offered. It is a time, so it means the same on every chain. A healthy
// scanner reaches the head every tick or within a few ticks of a finality
// jump; five minutes rides out a provider rate limit without flapping and
// bounds how long a finalized deposit can stay unobserved while payments are
// still offered.
const CryptoScannerMaxCatchUpAge = 5 * time.Minute

type rpcBlock struct {
	Number       string           `json:"number"`
	Hash         string           `json:"hash"`
	ParentHash   string           `json:"parentHash"`
	Timestamp    string           `json:"timestamp"`
	Transactions []rpcTransaction `json:"transactions"`
}

type rpcTransaction struct {
	Hash  string `json:"hash"`
	From  string `json:"from"`
	To    string `json:"to"`
	Value string `json:"value"`
}

type rpcLog struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
	BlockHash   string   `json:"blockHash"`
	TxHash      string   `json:"transactionHash"`
	LogIndex    string   `json:"logIndex"`
	Removed     bool     `json:"removed"`
}

type observedDeposit struct {
	Asset       string
	TxHash      string
	LogIndex    int64
	BlockNumber int64
	BlockHash   string
	From        string
	To          string
	Amount      string
}

// scanNetworkDeposits runs one tick of one network: it records the network's
// finalized deposits and credits them. Confirmed deposits are credited when the
// scan fails too, and while the network waits after a rate limit.
//
// Two checks follow a scan that ended without an error: of the deposit
// addresses' native balances, at the finalized head only, because many endpoints
// keep no older state, and of the blocks of credited deposits. Their failures
// have their own error stage, log lines and waits; they never fail the scan,
// whose result decides whether the network takes new payments.
func (cm *CryptoMonitor) scanNetworkDeposits(ctx context.Context, network NetworkConfig) {
	if !cm.depositScanActive(ctx) {
		if cm.metrics != nil && cm.metrics.CryptoScannerCaughtUp != nil {
			cm.metrics.CryptoScannerCaughtUp.DeleteLabelValues(network.Name)
		}
		cm.allocateConfirmedDepositEvents(ctx, network.Name)
		return
	}
	cm.stampCaughtUp(ctx, network.Name)
	pace := cm.networkScan(network.Name)
	if pace.waiting(time.Now()) {
		cm.allocateConfirmedDepositEvents(ctx, network.Name)
		return
	}
	pace.begin()
	var err error
	if len(network.GetRPCEndpoints()) == 0 {
		err = newCryptoScannerError("configuration", fmt.Errorf("%s is not configured", network.RPCEndpointEnv))
	} else {
		err = cm.scanRPCNetworkBlocks(ctx, network)
	}
	cm.allocateConfirmedDepositEvents(ctx, network.Name)
	cm.noteNetworkScanResult(ctx, network.Name, err)
	cm.stampCaughtUp(ctx, network.Name)
	pace.end(err, time.Now())
	if err != nil {
		return
	}
	if pace.atHead && !pace.balanceWait.waiting(time.Now()) {
		balanceErr := cm.reconcileNativeBalances(ctx, network)
		// A pass that only left out failed addresses has not recovered from them.
		if balanceErr != nil || len(pace.failedBalances) == 0 {
			cm.noteNativeBalanceResult(network.Name, balanceErr)
		}
		pace.balanceWait.endCheck(balanceErr, time.Now())
	}
	if !pace.recheckWait.waiting(time.Now()) {
		recheckErr := cm.reconcileAllocatedDepositCanonicality(ctx, network)
		// A pass that only left out unread blocks has not recovered from them.
		if recheckErr != nil || len(pace.unread) == 0 {
			cm.noteCheckResult(network.Name, "canonicality", "Crypto deposit recheck", recheckErr)
		}
		pace.recheckWait.endCheck(recheckErr, time.Now())
	}
}

// noteCheckResult counts a failed check behind the scan in the scanner error
// metric under its stage, and logs a network's failure only when its reason
// changes, plus once on recovery. It leaves the cursor row alone, whose error
// stops new payments.
func (cm *CryptoMonitor) noteCheckResult(network, stage, check string, err error) {
	key := network + "/" + stage
	if err == nil {
		cm.mu.Lock()
		_, failing := cm.checkFailures[key]
		delete(cm.checkFailures, key)
		cm.mu.Unlock()
		if failing {
			cm.logger.WithField("network", network).Info(check + " recovered")
		}
		return
	}
	reason := cryptoScannerErrorReason(err)
	if cm.metrics != nil && cm.metrics.CryptoScannerErrors != nil {
		cm.metrics.CryptoScannerErrors.WithLabelValues(network, stage, reason).Inc()
	}
	cm.mu.Lock()
	previous, failing := cm.checkFailures[key]
	if cm.checkFailures == nil {
		cm.checkFailures = map[string]string{}
	}
	cm.checkFailures[key] = reason
	cm.mu.Unlock()
	if failing && previous == reason {
		return
	}
	cm.logger.WithError(err).WithFields(logging.Fields{"network": network, "reason": reason}).Warn(check + " failed")
}

// reconcileCryptoAccounting runs one tick of the work no single network scan
// owns: crediting deposits on networks this process does not scan, missing tax
// documents, and custody metrics.
func (cm *CryptoMonitor) reconcileCryptoAccounting(ctx context.Context) {
	for name, network := range Networks {
		if network.IsTestnet && !cm.includeTestnets {
			cm.allocateConfirmedDepositEvents(ctx, name)
		}
	}
	cm.reconcileCompletedCryptoTopupInvoices(ctx)
	cm.refreshCryptoCustodyMetrics(ctx)
}

// depositScanActive reports whether any deposit address can exist. Deposit
// addresses are derived from the HD wallet xpub, so until hd_wallet_state holds
// one there is nothing to observe and the chain scan stays idle. The state is
// re-read every tick because an operator can initialize the xpub at runtime;
// each change of state or inactive reason is logged once.
func (cm *CryptoMonitor) depositScanActive(ctx context.Context) bool {
	reason := ""
	xpub, err := purserdb.New(cm.db).GetHDWalletXpub(ctx)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && strings.TrimSpace(xpub) == ""):
		reason = "HD wallet xpub is not initialized; no deposit address can exist"
	case err != nil:
		reason = "read hd_wallet_state: " + err.Error()
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.scanState == nil || *cm.scanState != reason {
		if reason == "" {
			cm.logger.Info("Crypto deposit scanner active")
		} else {
			cm.logger.WithField("reason", reason).Info("Crypto deposit scanner inactive")
		}
		cm.scanState = &reason
	}
	return reason == ""
}

// noteNetworkScanResult records every failed scan in the scanner error metric
// and cursor row, and logs a network's failure only when its stage or reason
// changes, plus once on recovery.
func (cm *CryptoMonitor) noteNetworkScanResult(ctx context.Context, network string, err error) {
	if err == nil {
		cm.mu.Lock()
		_, failing := cm.networkFailures[network]
		delete(cm.networkFailures, network)
		cm.mu.Unlock()
		if failing {
			cm.logger.WithField("network", network).Info("Crypto RPC scan recovered")
		}
		return
	}
	stage, reason := cryptoScannerErrorStage(err), cryptoScannerErrorReason(err)
	cm.recordScannerError(ctx, network, stage, reason, err.Error())
	key := stage + "/" + reason
	cm.mu.Lock()
	previous, failing := cm.networkFailures[network]
	if cm.networkFailures == nil {
		cm.networkFailures = map[string]string{}
	}
	cm.networkFailures[network] = key
	cm.mu.Unlock()
	if failing && previous == key {
		return
	}
	cm.logger.WithError(err).WithFields(logging.Fields{
		"network": network, "stage": stage, "reason": reason,
	}).Warn("Crypto RPC scan failed")
}

// scanRPCNetworkBlocks scans the network's finalized blocks from its cursor.
// The cursor and the deposits of a batch commit together, so a batch that fails
// or times out leaves both unchanged and the next tick scans it again.
func (cm *CryptoMonitor) scanRPCNetworkBlocks(ctx context.Context, network NetworkConfig) error {
	if err := cm.verifyRPCChainID(ctx, network); err != nil {
		return newCryptoScannerError("chain_id", err)
	}
	latest, err := cm.rpcBlockNumber(ctx, network)
	if err != nil {
		return newCryptoScannerError("latest_head", err)
	}
	finality, err := cm.quorumFinalityHead(ctx, network)
	if err != nil {
		return newCryptoScannerError("finalized_head", err)
	}
	if cm.metrics != nil && cm.metrics.CryptoScannerBlocks != nil {
		cm.metrics.CryptoScannerBlocks.WithLabelValues(network.Name, "latest").Set(float64(latest))
		cm.metrics.CryptoScannerBlocks.WithLabelValues(network.Name, "finalized").Set(float64(finality.Number))
	}
	safeHead := finality.Number
	next, lastBlock, lastHash, err := cm.loadOrCreateScanCursor(ctx, network, safeHead)
	if err != nil {
		return newCryptoScannerError("cursor_load", err)
	}
	if lastBlock.Valid && lastHash.Valid {
		canonical, blockErr := cm.rpcBlockByNumber(ctx, network, lastBlock.Int64, false)
		if blockErr != nil {
			return newCryptoScannerError("canonical_head", blockErr)
		}
		if canonical == nil || !strings.EqualFold(canonical.Hash, lastHash.String) {
			rewind := lastBlock.Int64 - int64(network.Confirmations)
			if rewind < 0 {
				rewind = 0
			}
			if err := cm.rewindScanCursor(ctx, network.Name, rewind); err != nil {
				return newCryptoScannerError("cursor_rewind", err)
			}
			next = rewind
		}
	}
	pace := cm.networkScan(network.Name)
	if next > safeHead {
		pace.atHead = true
		return newCryptoScannerError("cursor_update", cm.recordCaughtUp(ctx, network.Name, safeHead))
	}
	addresses, err := cm.knownDepositAddresses(ctx, network.Name)
	if err != nil {
		return newCryptoScannerError("deposit_addresses", err)
	}
	previousHash := ""
	if next == lastBlock.Int64+1 {
		previousHash = lastHash.String
	}
	head, err := cm.readNativeHead(ctx, network, finality, next, previousHash, addresses)
	if err != nil {
		return newCryptoScannerError("native_state", err)
	}
	started := time.Now()
	for step := int64(0); next <= safeHead; step++ {
		if step == cryptoScanTickMaxBatches || time.Since(started) >= cryptoScanTickBudget {
			return nil
		}
		end, err := cm.scanStep(ctx, network, next, head, addresses)
		if err != nil {
			return err
		}
		next = end + 1
	}
	pace.atHead = true
	return nil
}

// scannedBatch is what one endpoint reports for a block range: the hash of
// every block in it and the deposits to known addresses. key is its canonical
// form, which endpoints must match for the batch to be committed.
type scannedBatch struct {
	lastHash string
	events   []observedDeposit
	key      string
}

// scanBatch reads one batch of full blocks from next toward safeHead and
// commits it, returning the last block it covered. Every configured endpoint
// scans the range; the batch is committed only when a quorum of them reports
// the same block hashes and the same deposits.
func (cm *CryptoMonitor) scanBatch(ctx context.Context, network NetworkConfig, next, safeHead int64, addresses map[string]struct{}) (int64, error) {
	scan := cm.networkScan(network.Name)
	end := min(next+min(cryptoScanBatchBlocks, scan.stepLimit())-1, safeHead)
	scan.attempted = end - next + 1
	batch, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("blocks %d..%d", next, end),
		func(ctx context.Context, endpoint string) (scannedBatch, error) {
			return cm.scanEndpointBatch(ctx, endpoint, network, next, end, addresses)
		},
		func(batch scannedBatch) string { return batch.key })
	if err != nil {
		return 0, quorumStageError(err)
	}
	return end, newCryptoScannerError("batch_commit", cm.commitScanBatch(ctx, network.Name, next, end, safeHead, batch.lastHash, batch.events))
}

func (cm *CryptoMonitor) scanEndpointBatch(ctx context.Context, endpoint string, network NetworkConfig, next, end int64, addresses map[string]struct{}) (scannedBatch, error) {
	if len(addresses) == 0 {
		block, err := cm.quorumSource().endpointBlockByNumber(ctx, endpoint, end, false)
		if err != nil {
			return scannedBatch{}, newCryptoScannerError("empty_address_head", err)
		}
		return scannedBatch{lastHash: block.Hash, key: block.Hash}, nil
	}

	events, err := cm.scanUSDCLogs(ctx, endpoint, network, next, end, addresses)
	if err != nil {
		return scannedBatch{}, newCryptoScannerError("usdc_logs", err)
	}
	native, hashes, err := cm.endpointNativeTransfers(ctx, endpoint, next, end, addresses)
	if err != nil {
		return scannedBatch{}, err
	}
	events = append(events, native...)
	return scannedBatch{
		lastHash: hashes[len(hashes)-1], events: events,
		key: strings.Join(hashes, ",") + "#" + depositsKey(events),
	}, nil
}

// depositsKey is the canonical form of a set of deposits, which endpoints must
// report identically.
func depositsKey(events []observedDeposit) string {
	facts := make([]string, len(events))
	for index, event := range events {
		facts[index] = strings.ToLower(fmt.Sprintf("%s|%s|%d|%d|%s|%s|%s|%s",
			event.Asset, event.TxHash, event.LogIndex, event.BlockNumber, event.BlockHash, event.From, event.To, event.Amount))
	}
	sort.Strings(facts)
	return strings.Join(facts, ",")
}

// endpointNativeTransfers reads the full blocks from..to and returns the
// successful native transfers to the addresses and every block's hash. Its
// errors carry their scanner stage.
func (cm *CryptoMonitor) endpointNativeTransfers(ctx context.Context, endpoint string, from, to int64, addresses map[string]struct{}) ([]observedDeposit, []string, error) {
	blocks, err := cm.endpointBlocksByNumber(ctx, endpoint, from, to, true)
	if err != nil {
		return nil, nil, newCryptoScannerError("block_batch", err)
	}
	var native []observedDeposit
	hashes := make([]string, len(blocks))
	for index := range blocks {
		block := &blocks[index]
		hashes[index] = strings.ToLower(block.Hash)
		for _, transaction := range block.Transactions {
			to := strings.ToLower(transaction.To)
			if _, ok := addresses[to]; !ok {
				continue
			}
			amount, err := hexQuantityToDecimal(transaction.Value)
			if err != nil {
				return nil, nil, newCryptoScannerError("native_value", fmt.Errorf("transaction %s: %w", transaction.Hash, err))
			}
			if amount == "0" {
				continue
			}
			native = append(native, observedDeposit{
				Asset: "ETH", TxHash: transaction.Hash, LogIndex: -1,
				BlockNumber: from + int64(index), BlockHash: block.Hash,
				From: strings.ToLower(transaction.From), To: to, Amount: amount,
			})
		}
	}
	succeeded, err := cm.endpointSucceededTransfers(ctx, endpoint, native)
	if err != nil {
		return nil, nil, newCryptoScannerError("native_receipts", err)
	}
	return succeeded, hashes, nil
}

type rpcReceipt struct {
	Status      string `json:"status"`
	To          string `json:"to"`
	BlockHash   string `json:"blockHash"`
	BlockNumber string `json:"blockNumber"`
}

// endpointSucceededTransfers keeps the native transfers whose receipt shows
// success in the block the transfer was observed in. A reverted transaction
// moves no value even though its block lists it with one.
func (cm *CryptoMonitor) endpointSucceededTransfers(ctx context.Context, endpoint string, transfers []observedDeposit) ([]observedDeposit, error) {
	if len(transfers) == 0 {
		return nil, nil
	}
	receipts := make([]*rpcReceipt, len(transfers))
	for start := 0; start < len(transfers); start += int(cryptoScanBatchBlocks) {
		stop := min(start+int(cryptoScanBatchBlocks), len(transfers))
		calls := make([]RPCBatchCall, 0, stop-start)
		for index := start; index < stop; index++ {
			calls = append(calls, RPCBatchCall{
				Method: "eth_getTransactionReceipt", Params: []any{transfers[index].TxHash}, Result: &receipts[index],
			})
		}
		if err := cm.rpc.BatchCallEndpoint(ctx, endpoint, calls); err != nil {
			return nil, err
		}
	}
	succeeded := make([]observedDeposit, 0, len(transfers))
	for index, transfer := range transfers {
		receipt := receipts[index]
		if receipt == nil || !strings.EqualFold(receipt.BlockHash, transfer.BlockHash) {
			return nil, fmt.Errorf("receipt for %s is unavailable in block %s", transfer.TxHash, transfer.BlockHash)
		}
		if !strings.EqualFold(receipt.To, transfer.To) {
			return nil, fmt.Errorf("receipt for %s names recipient %s, block lists %s", transfer.TxHash, receipt.To, transfer.To)
		}
		ok, err := ParseReceiptStatus(receipt.Status)
		if err != nil {
			return nil, fmt.Errorf("receipt for %s: %w", transfer.TxHash, err)
		}
		if ok {
			succeeded = append(succeeded, transfer)
		}
	}
	return succeeded, nil
}

type cryptoScannerError struct {
	stage string
	err   error
}

func (e *cryptoScannerError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *cryptoScannerError) Unwrap() error { return e.err }

func newCryptoScannerError(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &cryptoScannerError{stage: stage, err: err}
}

func cryptoScannerErrorStage(err error) string {
	var scanErr *cryptoScannerError
	if errors.As(err, &scanErr) {
		return scanErr.stage
	}
	return "unknown"
}

func cryptoScannerErrorReason(err error) string {
	switch {
	case errors.Is(err, errRPCQuorum):
		return "quorum"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errRPCResultNull):
		return "invalid_response"
	}
	var refusal *rpcError
	if errors.As(err, &refusal) {
		switch {
		case refusal.rateLimited():
			return "rate_limited"
		case refusal.accessRefused():
			return "authentication"
		case refusal.sizeRefused():
			return "response_too_large"
		case refusal.status == http.StatusOK:
			return "rpc_response"
		default:
			return "provider_http"
		}
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "invalid character"), strings.Contains(message, "cannot unmarshal"), strings.Contains(message, "no usable"):
		return "invalid_response"
	case strings.Contains(message, "not configured"), strings.Contains(message, "is required in production"), strings.Contains(message, "chain id mismatch"):
		return "configuration"
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return "network"
	}
	return "internal"
}

func (cm *CryptoMonitor) loadOrCreateScanCursor(ctx context.Context, network NetworkConfig, safeHead int64) (int64, sql.NullInt64, sql.NullString, error) {
	queries := purserdb.New(cm.db)
	cursor, err := queries.GetCryptoScanCursor(ctx, network.Name)
	// A failure recorded before the first cursor leaves a row at block 0, which
	// is no place to start: it is anchored like a missing one.
	if err == nil && (cursor.NextBlock > 0 || cursor.LastScannedBlock.Valid) {
		return cursor.NextBlock, cursor.LastScannedBlock, cursor.LastScannedBlockHash, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, sql.NullInt64{}, sql.NullString{}, err
	}
	addresses, err := queries.ListKnownCryptoDepositAddresses(ctx, network.Name)
	if err != nil {
		return 0, sql.NullInt64{}, sql.NullString{}, err
	}
	start, err := cryptoScannerStartBlock(network.Name, safeHead, len(addresses))
	if err != nil {
		return 0, sql.NullInt64{}, sql.NullString{}, err
	}
	err = queries.EnsureCryptoScanCursor(ctx, purserdb.EnsureCryptoScanCursorParams{
		Network: network.Name, NextBlock: start,
		SafeHeadBlock: sql.NullInt64{Int64: safeHead, Valid: true},
	})
	if err != nil {
		return 0, sql.NullInt64{}, sql.NullString{}, err
	}
	cursor, err = queries.GetCryptoScanCursor(ctx, network.Name)
	return cursor.NextBlock, cursor.LastScannedBlock, cursor.LastScannedBlockHash, err
}

// cryptoScannerStartBlock picks where a network's first cursor starts. An
// explicit CRYPTO_SCAN_START_BLOCK_<NETWORK> always wins. Without one, a
// network with no issued deposit addresses starts at the safe head: a transfer
// to an address can only land after the address is issued, which is after the
// current finalized head. Only a network that already has addresses but no
// cursor needs the explicit anchor in production, because starting at the head
// could skip deposits to those addresses; outside production it starts 1000
// blocks behind the safe head.
func cryptoScannerStartBlock(network string, safeHead int64, knownAddresses int) (int64, error) {
	key := cryptoNetworkEnvKey("CRYPTO_SCAN_START_BLOCK", network)
	start, explicit, err := explicitCryptoScannerStart(key)
	if err != nil || explicit {
		return start, err
	}
	if knownAddresses == 0 {
		return max(safeHead, 0), nil
	}
	if appconfig.Runtime().IsProduction() {
		return 0, fmt.Errorf("%s is required in production: %d deposit addresses exist on %s without a scan cursor", key, knownAddresses, network)
	}
	return max(safeHead-1000, 0), nil
}

func explicitCryptoScannerStart(key string) (int64, bool, error) {
	value := appconfig.Runtime().NetworkSetting(key)
	if value == "" {
		return 0, false, nil
	}
	start, err := strconv.ParseInt(value, 10, 64)
	if err != nil || start < 0 {
		return 0, true, fmt.Errorf("%s must be a non-negative block number", key)
	}
	return start, true, nil
}

// ValidateCryptoScannerStart rejects a malformed explicit start block. An
// absent value is valid: the scanner derives the start or records why it
// cannot, which readiness sees through the cursor's last error.
func ValidateCryptoScannerStart(network string) error {
	_, _, err := explicitCryptoScannerStart(cryptoNetworkEnvKey("CRYPTO_SCAN_START_BLOCK", network))
	return err
}

func (cm *CryptoMonitor) knownDepositAddresses(ctx context.Context, network string) (map[string]struct{}, error) {
	rows, err := purserdb.New(cm.db).ListKnownCryptoDepositAddresses(ctx, network)
	if err != nil {
		return nil, err
	}
	addresses := map[string]struct{}{}
	for _, address := range rows {
		addresses[address] = struct{}{}
	}
	return addresses, nil
}

func (cm *CryptoMonitor) scanUSDCLogs(ctx context.Context, endpoint string, network NetworkConfig, from, to int64, addresses map[string]struct{}) ([]observedDeposit, error) {
	transferTopic := "0x" + hex.EncodeToString(crypto.Keccak256([]byte("Transfer(address,address,uint256)")))
	destinationTopics := make([]string, 0, len(addresses))
	for address := range addresses {
		destinationTopics = append(destinationTopics, "0x"+strings.Repeat("0", 24)+strings.TrimPrefix(address, "0x"))
	}
	sort.Strings(destinationTopics)
	var logs []rpcLog
	for start := 0; start < len(destinationTopics); start += cryptoScanTopicBatchSize {
		end := start + cryptoScanTopicBatchSize
		if end > len(destinationTopics) {
			end = len(destinationTopics)
		}
		shardLogs, err := cm.scanUSDCLogShard(ctx, endpoint, network, from, to, transferTopic, destinationTopics[start:end])
		if err != nil {
			return nil, err
		}
		logs = append(logs, shardLogs...)
	}
	events := make([]observedDeposit, 0, len(logs))
	for _, log := range logs {
		// The eth_getLogs filter is the provider's promise, not proof: a log
		// another contract emitted, or one that is not an ERC-20 Transfer, would
		// otherwise credit a fake token as USDC.
		if !strings.EqualFold(log.Address, network.USDCContract) || len(log.Topics) != 3 || !strings.EqualFold(log.Topics[0], transferTopic) {
			cm.logger.WithFields(logging.Fields{
				"network": network.Name, "tx_hash": log.TxHash, "address": log.Address, "topics": len(log.Topics),
			}).Warn("Dropping eth_getLogs result that is not a USDC Transfer")
			continue
		}
		if log.Removed {
			continue
		}
		if len(log.Topics[1]) != 66 || len(log.Topics[2]) != 66 {
			return nil, fmt.Errorf("USDC transfer %s has malformed parties", log.TxHash)
		}
		toAddress := "0x" + log.Topics[2][len(log.Topics[2])-40:]
		if _, ok := addresses[strings.ToLower(toAddress)]; !ok {
			continue
		}
		amount, amountErr := hexQuantityToDecimal(log.Data)
		logIndex, indexErr := parseRPCInt64(log.LogIndex)
		blockNumber, blockErr := parseRPCInt64(log.BlockNumber)
		if err := errors.Join(amountErr, indexErr, blockErr); err != nil {
			return nil, fmt.Errorf("USDC transfer %s: %w", log.TxHash, err)
		}
		if amount == "0" {
			continue
		}
		events = append(events, observedDeposit{
			Asset: "USDC", TxHash: log.TxHash, LogIndex: logIndex,
			BlockNumber: blockNumber, BlockHash: log.BlockHash,
			From: "0x" + log.Topics[1][len(log.Topics[1])-40:], To: strings.ToLower(toAddress), Amount: amount,
		})
	}
	return events, nil
}

// scanUSDCLogShard reads the transfers to the topics' addresses in from..to, in
// ranges no wider than the endpoint has shown to accept.
//
// A query refused for its size is split at once, by blocks, or by addresses
// when the refusal names them or one block is left. Any other failure ends the
// read. If a smaller query could still avoid it, the endpoint's next read asks
// for half the blocks: a limit reported in words this code does not know, or a
// query too slow to answer, delays the scan by a few ticks instead of holding
// it for good.
func (cm *CryptoMonitor) scanUSDCLogShard(ctx context.Context, endpoint string, network NetworkConfig, from, to int64, transferTopic string, destinationTopics []string) ([]rpcLog, error) {
	key := chainEndpointKey(network, endpoint)
	if blocks, limit := to-from+1, cm.logSpan(key); blocks > limit {
		var logs []rpcLog
		for start := from; start <= to; {
			end := min(start+cm.logSpan(key)-1, to)
			part, err := cm.scanUSDCLogShard(ctx, endpoint, network, start, end, transferTopic, destinationTopics)
			if err != nil {
				return nil, err
			}
			logs = append(logs, part...)
			start = end + 1
		}
		return logs, nil
	}
	var logs []rpcLog
	err := cm.rpc.CallEndpoint(ctx, endpoint, "eth_getLogs", []any{map[string]any{
		"fromBlock": fmt.Sprintf("0x%x", from), "toBlock": fmt.Sprintf("0x%x", to),
		"address": network.USDCContract, "topics": []any{transferTopic, nil, destinationTopics},
	}}, &logs)
	if err == nil {
		cm.noteLogSpanAccepted(key, to-from+1)
		return logs, nil
	}
	var refusal *rpcError
	answered := errors.As(err, &refusal)
	if ctx.Err() != nil || (answered && (refusal.rateLimited() || refusal.accessRefused() || (refusal.status >= http.StatusInternalServerError && !refusal.sizeRefused()))) ||
		(!answered && !errors.Is(err, context.DeadlineExceeded)) {
		return nil, err
	}
	blocks := to - from + 1
	byAddress := len(destinationTopics) > 1 && (blocks == 1 || (answered && containsAny(refusal.message, []string{"topic", "address"})))
	if !byAddress {
		cm.shrinkLogSpan(key, blocks/2)
	}
	if !answered || (!refusal.sizeRefused() && !byAddress) || (blocks == 1 && !byAddress) {
		return nil, err
	}
	leftTo, rightFrom := to, from
	leftTopics, rightTopics := destinationTopics, destinationTopics
	if byAddress {
		middle := len(destinationTopics) / 2
		leftTopics, rightTopics = destinationTopics[:middle], destinationTopics[middle:]
	} else {
		leftTo = from + blocks/2 - 1
		rightFrom = leftTo + 1
	}
	left, err := cm.scanUSDCLogShard(ctx, endpoint, network, from, leftTo, transferTopic, leftTopics)
	if err != nil {
		return nil, err
	}
	right, err := cm.scanUSDCLogShard(ctx, endpoint, network, rightFrom, to, transferTopic, rightTopics)
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

func (cm *CryptoMonitor) commitScanBatch(ctx context.Context, network string, from, to, safeHead int64, lastHash string, events []observedDeposit) error {
	err := database.WithRetryablePostgresTx(ctx, cm.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		for _, event := range events {
			err := queries.UpsertObservedCryptoDeposit(ctx, purserdb.UpsertObservedCryptoDepositParams{
				Network: network, Asset: event.Asset, TxHash: event.TxHash, LogIndex: event.LogIndex,
				BlockNumber: event.BlockNumber, BlockHash: event.BlockHash,
				FromAddress: sql.NullString{String: event.From, Valid: event.From != ""},
				ToAddress:   event.To, AmountBaseUnits: event.Amount,
			})
			if err != nil {
				return err
			}
		}
		rows, err := queries.AdvanceCryptoScanCursor(ctx, purserdb.AdvanceCryptoScanCursorParams{
			LastScannedBlock:     to,
			LastScannedBlockHash: sql.NullString{String: lastHash, Valid: true},
			SafeHeadBlock:        safeHead,
			Network:              network, ExpectedNextBlock: from,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return fmt.Errorf("crypto scan cursor changed concurrently")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if cm.metrics != nil && cm.metrics.CryptoScannerBlocks != nil {
		cm.metrics.CryptoScannerBlocks.WithLabelValues(network, "cursor").Set(float64(to))
	}
	cm.networkScan(network).committed(from, to, lastHash, events)
	return nil
}

func (cm *CryptoMonitor) rewindScanCursor(ctx context.Context, network string, block int64) error {
	return database.WithRetryablePostgresTx(ctx, cm.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		if err := queries.MarkCryptoDepositsReorgedFromBlock(ctx, purserdb.MarkCryptoDepositsReorgedFromBlockParams{Network: network, BlockNumber: block}); err != nil {
			return err
		}
		if err := queries.ResetCryptoNativeBalanceChecksFromBlock(ctx, purserdb.ResetCryptoNativeBalanceChecksFromBlockParams{Network: network, BlockNumber: sql.NullInt64{Int64: block, Valid: true}}); err != nil {
			return err
		}
		return queries.RewindCryptoScanCursor(ctx, purserdb.RewindCryptoScanCursorParams{BlockNumber: block, Network: network})
	})
}

// rpcBlockNumber reads the latest head, which is reported as a metric and
// never acted on, from the first chain-verified endpoint that answers.
func (cm *CryptoMonitor) rpcBlockNumber(ctx context.Context, network NetworkConfig) (int64, error) {
	endpoints, _, err := configuredEndpoints(network)
	if err != nil {
		return 0, err
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := askEndpoints(readCtx, cm.quorumSource(), network, endpoints, func(ctx context.Context, endpoint string) (int64, error) {
		var value string
		if callErr := cm.rpc.CallEndpoint(ctx, endpoint, "eth_blockNumber", []any{}, &value); callErr != nil {
			return 0, callErr
		}
		return parseRPCInt64(value)
	})
	var firstErr error
	for range endpoints {
		answer := <-answers
		if answer.err == nil {
			return answer.value, nil
		}
		firstErr = cmp.Or(firstErr, answer.err)
	}
	return 0, firstErr
}

// rpcBlockByNumber returns the block a quorum of endpoints agrees on, compared
// by hash.
func (cm *CryptoMonitor) rpcBlockByNumber(ctx context.Context, network NetworkConfig, number int64, transactions bool) (*rpcBlock, error) {
	return quorumBlock(ctx, cm.quorumSource(), network, number, transactions)
}

func quorumBlock(ctx context.Context, source quorumSource, network NetworkConfig, number int64, transactions bool) (*rpcBlock, error) {
	return quorumRead(ctx, source, network, fmt.Sprintf("block %d", number),
		func(ctx context.Context, endpoint string) (*rpcBlock, error) {
			return source.endpointBlockByNumber(ctx, endpoint, number, transactions)
		},
		func(block *rpcBlock) string { return strings.ToLower(block.Hash) })
}

func (source quorumSource) endpointBlockByNumber(ctx context.Context, endpoint string, number int64, transactions bool) (*rpcBlock, error) {
	if !transactions {
		var header rpcBlockHeader
		if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", number), false}, &header); err != nil {
			return nil, err
		}
		if header.Hash == "" {
			return nil, fmt.Errorf("block %d is unavailable", number)
		}
		return &rpcBlock{Number: header.Number, Hash: header.Hash}, nil
	}
	var block rpcBlock
	if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", number), transactions}, &block); err != nil {
		return nil, err
	}
	if block.Hash == "" {
		return nil, fmt.Errorf("block %d is unavailable", number)
	}
	return &block, nil
}

func (cm *CryptoMonitor) endpointBlocksByNumber(ctx context.Context, endpoint string, from, to int64, transactions bool) ([]rpcBlock, error) {
	if from < 0 || to < from || to-from+1 > cryptoScanBatchBlocks {
		return nil, fmt.Errorf("invalid RPC block batch %d..%d", from, to)
	}
	if from == to {
		block, err := cm.quorumSource().endpointBlockByNumber(ctx, endpoint, from, transactions)
		if err != nil {
			return nil, err
		}
		return []rpcBlock{*block}, nil
	}
	blocks := make([]rpcBlock, to-from+1)
	calls := make([]RPCBatchCall, len(blocks))
	for i := range blocks {
		calls[i] = RPCBatchCall{
			Method: "eth_getBlockByNumber",
			Params: []any{fmt.Sprintf("0x%x", from+int64(i)), transactions},
			Result: &blocks[i],
		}
	}
	if err := cm.rpc.BatchCallEndpoint(ctx, endpoint, calls); err != nil {
		return nil, err
	}
	for i := range blocks {
		if blocks[i].Hash == "" {
			return nil, fmt.Errorf("block %d is unavailable", from+int64(i))
		}
	}
	return blocks, nil
}

func (cm *CryptoMonitor) recordCaughtUp(ctx context.Context, network string, safeHead int64) error {
	return purserdb.New(cm.db).RecordCryptoScannerCaughtUp(ctx, purserdb.RecordCryptoScannerCaughtUpParams{
		SafeHeadBlock: sql.NullInt64{Int64: safeHead, Valid: true}, Network: network,
	})
}

// stampCaughtUp exports when the network's cursor last reached the finalized
// head, as its row records it, so a restarted process and every replica show
// the same time. A network that never caught up shows since when it could have:
// its first deposit address, or the wallet key. A network without a cursor row
// shows nothing until its first tick ends.
func (cm *CryptoMonitor) stampCaughtUp(ctx context.Context, network string) {
	if cm.metrics == nil || cm.metrics.CryptoScannerCaughtUp == nil {
		return
	}
	at, err := purserdb.New(cm.db).GetCryptoScannerCaughtUpTime(ctx, network)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			cm.logger.WithError(err).WithField("network", network).Warn("Failed to read when the crypto scanner last caught up")
		}
		return
	}
	cm.metrics.CryptoScannerCaughtUp.WithLabelValues(network).Set(float64(at.Unix()))
}

// CryptoScannerReadinessError reports why a network's deposit scanner cannot
// back new crypto payments, judged from its cursor row: its last scan failed,
// or its cursor has not reached the finalized head (scanned_at) within
// CryptoScannerMaxCatchUpAge. A stalled provider fails both.
func CryptoScannerReadinessError(scannedAt sql.NullTime, lastError sql.NullString, lagBlocks sql.NullInt64, now time.Time) error {
	if lastError.Valid && strings.TrimSpace(lastError.String) != "" {
		return fmt.Errorf("is unhealthy: %s", lastError.String)
	}
	if !scannedAt.Valid {
		return fmt.Errorf("has never reached the finalized head")
	}
	if age := now.Sub(scannedAt.Time); age > CryptoScannerMaxCatchUpAge {
		return fmt.Errorf("has not reached the finalized head for %s (%d finalized blocks unscanned)", age.Round(time.Second), lagBlocks.Int64)
	}
	return nil
}

func (cm *CryptoMonitor) recordScannerError(ctx context.Context, network, stage, reason, message string) {
	if cm.metrics != nil && cm.metrics.CryptoScannerErrors != nil {
		cm.metrics.CryptoScannerErrors.WithLabelValues(network, stage, reason).Inc()
	}
	_ = purserdb.New(cm.db).RecordCryptoScannerError(ctx, purserdb.RecordCryptoScannerErrorParams{
		Network: network, Message: sql.NullString{String: message, Valid: true},
	})
}

func hexQuantityToDecimal(value string) (string, error) {
	quantity, err := parseRPCQuantity(value)
	if err != nil {
		return "", err
	}
	return quantity.String(), nil
}

// allocateConfirmedDepositEvents credits the network's confirmed deposits.
func (cm *CryptoMonitor) allocateConfirmedDepositEvents(ctx context.Context, network string) {
	rows, err := purserdb.New(cm.db).ListConfirmedCryptoDepositAllocations(ctx, network)
	if err != nil {
		cm.logger.WithError(err).WithField("network", network).Warn("Failed to load confirmed crypto deposit events")
		return
	}
	for _, row := range rows {
		wallet := PendingWallet{
			ID: row.WalletID, TenantID: row.TenantID, Purpose: row.Purpose,
			Asset: row.Asset, Network: row.Network, WalletAddress: row.WalletAddress, ExpiresAt: row.ExpiresAt,
		}
		if row.InvoiceID != "" {
			wallet.InvoiceID = &row.InvoiceID
		}
		if row.ExpectedAmountCents.Valid {
			wallet.ExpectedAmountCents = &row.ExpectedAmountCents.Int64
		}
		if row.ExpectedAmountBaseUnits != "" {
			wallet.ExpectedAmountBaseUnits, _ = new(big.Int).SetString(row.ExpectedAmountBaseUnits, 10)
		}
		if row.QuotedPriceUsd != "" {
			wallet.QuotedPriceUSD, _ = decimal.NewFromString(row.QuotedPriceUsd)
		}
		record, recordErr := storedFXRecord(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		if recordErr != nil {
			cm.logger.WithError(recordErr).WithField("wallet_id", row.WalletID).Warn("Crypto wallet has unreadable FX fields")
			continue
		}
		wallet.FX = record
		if len(row.TaxProfileSnapshot) > 0 {
			if err = json.Unmarshal(row.TaxProfileSnapshot, &wallet.TaxProfile); err != nil {
				cm.logger.WithError(err).Warn("Invalid retained crypto tax snapshot")
				continue
			}
		}
		wallet.TaxDocumentKind = row.TaxDocumentKind
		wallet.QuoteSource = row.QuoteSource
		wallet.CreditedAmountCurrency = row.CreditedAmountCurrency
		wallet.ClientIP = row.ClientIp
		if row.InvoiceCurrency != "" {
			wallet.InvoiceAmount = &row.InvoiceAmount
			wallet.InvoiceCurrency = &row.InvoiceCurrency
		}
		cm.allocateObservedDeposit(ctx, row.EventID, row.TxHash, row.BlockNumber, row.AmountBaseUnits, wallet)
	}
}

// cryptoPriceLockedOverpaymentReviewReason marks a receipt of a market-priced
// asset that exceeds its quote by more than priceLockedOverpaymentTolerancePct.
const cryptoPriceLockedOverpaymentReviewReason = "deposit_exceeds_price_locked_quote"

// priceLockedOverpaymentTolerancePct bounds the surplus credited at a quote's
// locked price. The quote stays valid for hours, so an unbounded surplus would
// let a payer buy any amount of credit at a stale market price.
const priceLockedOverpaymentTolerancePct = 1

// exceedsPriceLockedQuote reports whether a receipt of an asset priced from a
// market feed exceeds its quote beyond the tolerance. One-to-one assets carry
// no market price and are credited for their whole receipt.
func exceedsPriceLockedQuote(wallet PendingWallet, received *big.Int) bool {
	if wallet.QuoteSource == "one_to_one" || wallet.ExpectedAmountBaseUnits == nil || received == nil {
		return false
	}
	limit := new(big.Int).Mul(wallet.ExpectedAmountBaseUnits, big.NewInt(100+priceLockedOverpaymentTolerancePct))
	return new(big.Int).Mul(received, big.NewInt(100)).Cmp(limit) > 0
}

func (cm *CryptoMonitor) allocateObservedDeposit(ctx context.Context, eventID, txHash string, blockNumber int64, amount string, wallet PendingWallet) {
	network, ok := Networks[wallet.Network]
	if !ok || wallet.ExpectedAmountBaseUnits == nil {
		return
	}
	baseUnits, ok := new(big.Int).SetString(amount, 10)
	if !ok || baseUnits.Sign() <= 0 {
		return
	}
	decimals, ok := TokenDecimals(wallet.Asset)
	if !ok {
		return
	}
	expectedAmount, _ := decimal.NewFromBigInt(wallet.ExpectedAmountBaseUnits, -decimals).Float64()
	tx := CryptoTransaction{
		EventID: eventID, Hash: txHash, To: wallet.WalletAddress, Value: amount,
		Confirmations: network.Confirmations, BlockNumber: blockNumber, BlockTime: time.Now().UTC(),
	}
	match := cm.evaluatePayment(tx, wallet, expectedAmount, network)
	if !match.amountSeen {
		_ = purserdb.New(cm.db).MarkCryptoDepositAllocationReview(ctx, purserdb.MarkCryptoDepositAllocationReviewParams{
			WalletID: wallet.ID, AllocationError: sql.NullString{String: "deposit amount does not match allocatable quote", Valid: true}, EventID: eventID,
		})
		return
	}
	if wallet.Purpose == "invoice" && match.txBaseUnits.Cmp(wallet.ExpectedAmountBaseUnits) < 0 {
		cm.markDepositForReview(wallet, tx, match.txBaseUnits, "invoice payment is below the exact quote")
		_ = purserdb.New(cm.db).MarkCryptoDepositAllocationReview(ctx, purserdb.MarkCryptoDepositAllocationReviewParams{
			WalletID: wallet.ID, AllocationError: sql.NullString{String: "invoice payment is below the exact quote", Valid: true}, EventID: eventID,
		})
		return
	}
	if exceedsPriceLockedQuote(wallet, match.txBaseUnits) {
		cm.markDepositForReview(wallet, tx, match.txBaseUnits, cryptoPriceLockedOverpaymentReviewReason)
		_ = purserdb.New(cm.db).MarkCryptoDepositAllocationReview(ctx, purserdb.MarkCryptoDepositAllocationReviewParams{
			WalletID: wallet.ID, AllocationError: sql.NullString{String: cryptoPriceLockedOverpaymentReviewReason, Valid: true}, EventID: eventID,
		})
		return
	}
	if time.Now().After(wallet.ExpiresAt) {
		cm.markDepositForReview(wallet, tx, match.txBaseUnits, cryptoQuoteExpiredReviewReason)
		if eventID != "" {
			_ = purserdb.New(cm.db).MarkCryptoDepositAllocationReview(ctx, purserdb.MarkCryptoDepositAllocationReviewParams{
				WalletID: wallet.ID, AllocationError: sql.NullString{String: cryptoQuoteExpiredReviewReason, Valid: true}, EventID: eventID,
			})
		}
		return
	}
	cm.confirmPayment(wallet, tx, match.txBaseUnits, match.txAmount)
}
