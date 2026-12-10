//nolint:govet,errcheck // Scanner branches use local error scopes; review-state writes are best-effort after durable observation.
package handlers

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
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

const cryptoScanBatchBlocks = int64(100)
const cryptoScanTopicBatchSize = 100

// One tick scans a network until its cursor reaches the finalized head, up to
// 50 batches or 20 s. Arbitrum's finalized head advances in jumps of thousands
// of blocks when L1 finalizes a batch; 50 batches (5,000 blocks) clear such a
// jump in one tick, and the time bound keeps a slow provider on one network
// from delaying the scans of the others, which run after it in the same tick.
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

func (cm *CryptoMonitor) scanRPCDeposits(ctx context.Context) {
	if cm.depositScanActive(ctx) {
		for _, network := range DepositNetworks(cm.includeTestnets) {
			var err error
			if !cm.caughtUpStamped[network.Name] {
				if cm.caughtUpStamped == nil {
					cm.caughtUpStamped = map[string]bool{}
				}
				cm.caughtUpStamped[network.Name] = true
				cm.noteCaughtUp(network.Name, time.Now())
			}
			if network.GetRPCEndpointWithDefault() == "" {
				err = newCryptoScannerError("configuration", fmt.Errorf("%s is not configured", network.RPCEndpointEnv))
			} else {
				err = cm.scanRPCNetwork(ctx, network)
			}
			cm.noteNetworkScanResult(ctx, network.Name, err)
		}
	}
	cm.allocateConfirmedDepositEvents(ctx)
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
	if cm.networkFailures == nil {
		cm.networkFailures = map[string]string{}
	}
	previous, failing := cm.networkFailures[network]
	if err == nil {
		if failing {
			delete(cm.networkFailures, network)
			cm.logger.WithField("network", network).Info("Crypto RPC scan recovered")
		}
		return
	}
	stage, reason := cryptoScannerErrorStage(err), cryptoScannerErrorReason(err)
	cm.recordScannerError(ctx, network, stage, reason, err.Error())
	key := stage + "/" + reason
	if failing && previous == key {
		return
	}
	cm.networkFailures[network] = key
	cm.logger.WithError(err).WithFields(logging.Fields{
		"network": network, "stage": stage, "reason": reason,
	}).Warn("Crypto RPC scan failed")
}

func (cm *CryptoMonitor) scanRPCNetwork(ctx context.Context, network NetworkConfig) error {
	if err := cm.verifyRPCChainID(ctx, network); err != nil {
		return newCryptoScannerError("chain_id", err)
	}
	latest, err := cm.rpcBlockNumber(ctx, network)
	if err != nil {
		return newCryptoScannerError("latest_head", err)
	}
	finality, err := GetFinalityHead(ctx, cm.rpc, network)
	if err != nil {
		return newCryptoScannerError("finalized_head", err)
	}
	if cm.metrics != nil && cm.metrics.CryptoScannerBlocks != nil {
		cm.metrics.CryptoScannerBlocks.WithLabelValues(network.Name, "latest").Set(float64(latest))
		cm.metrics.CryptoScannerBlocks.WithLabelValues(network.Name, "finalized").Set(float64(finality.Number))
	}
	if err := cm.reconcileAllocatedDepositCanonicality(ctx, network); err != nil {
		return newCryptoScannerError("canonicality", err)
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
	if next > safeHead {
		return newCryptoScannerError("cursor_update", cm.recordCaughtUp(ctx, network.Name, safeHead))
	}
	addresses, err := cm.knownDepositAddresses(ctx, network.Name)
	if err != nil {
		return newCryptoScannerError("deposit_addresses", err)
	}
	started := time.Now()
	for batch := int64(0); next <= safeHead; batch++ {
		if batch == cryptoScanTickMaxBatches || time.Since(started) >= cryptoScanTickBudget {
			return nil
		}
		end, err := cm.scanBatch(ctx, network, next, safeHead, addresses)
		if err != nil {
			return err
		}
		next = end + 1
	}
	return nil
}

// scanBatch scans one batch from next toward safeHead and commits it, returning
// the last block it covered.
func (cm *CryptoMonitor) scanBatch(ctx context.Context, network NetworkConfig, next, safeHead int64, addresses map[string]struct{}) (int64, error) {
	end := next + cryptoScanBatchBlocks - 1
	if end > safeHead {
		end = safeHead
	}
	if len(addresses) == 0 {
		block, err := cm.rpcBlockByNumber(ctx, network, end, false)
		if err != nil {
			return 0, newCryptoScannerError("empty_address_head", err)
		}
		return end, newCryptoScannerError("batch_commit", cm.commitScanBatch(ctx, network.Name, next, end, safeHead, block.Hash, nil))
	}

	events, err := cm.scanUSDCLogs(ctx, network, next, end, addresses)
	if err != nil {
		return 0, newCryptoScannerError("usdc_logs", err)
	}
	blocks, err := cm.rpcBlocksByNumber(ctx, network, next, end, true)
	if err != nil {
		return 0, newCryptoScannerError("block_batch", err)
	}
	for index := range blocks {
		blockNumber := next + int64(index)
		block := &blocks[index]
		for _, transaction := range block.Transactions {
			to := strings.ToLower(transaction.To)
			if _, ok := addresses[to]; !ok || isZeroHex(transaction.Value) {
				continue
			}
			amount, err := hexQuantityToDecimal(transaction.Value)
			if err != nil || amount == "0" {
				continue
			}
			events = append(events, observedDeposit{
				Asset: "ETH", TxHash: transaction.Hash, LogIndex: -1,
				BlockNumber: blockNumber, BlockHash: block.Hash,
				From: strings.ToLower(transaction.From), To: to, Amount: amount,
			})
		}
	}
	return end, newCryptoScannerError("batch_commit", cm.commitScanBatch(ctx, network.Name, next, end, safeHead, blocks[len(blocks)-1].Hash, events))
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
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "rpc http 429"):
		return "rate_limited"
	case strings.Contains(message, "rpc http 401"), strings.Contains(message, "rpc http 403"):
		return "authentication"
	case strings.Contains(message, "rpc http 5"):
		return "provider_http"
	case strings.Contains(message, "rpc error:"):
		return "rpc_response"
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
	if err == nil {
		return cursor.NextBlock, cursor.LastScannedBlock, cursor.LastScannedBlockHash, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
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

func (cm *CryptoMonitor) scanUSDCLogs(ctx context.Context, network NetworkConfig, from, to int64, addresses map[string]struct{}) ([]observedDeposit, error) {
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
		shardLogs, err := cm.scanUSDCLogShard(ctx, network, from, to, transferTopic, destinationTopics[start:end])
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
		if log.Removed || len(log.Topics[1]) < 42 || len(log.Topics[2]) < 42 {
			continue
		}
		toAddress := "0x" + log.Topics[2][len(log.Topics[2])-40:]
		if _, ok := addresses[strings.ToLower(toAddress)]; !ok {
			continue
		}
		amount, err := hexQuantityToDecimal(log.Data)
		if err != nil || amount == "0" {
			continue
		}
		events = append(events, observedDeposit{
			Asset: "USDC", TxHash: log.TxHash, LogIndex: parseHexInt64(log.LogIndex),
			BlockNumber: parseHexInt64(log.BlockNumber), BlockHash: log.BlockHash,
			From: "0x" + log.Topics[1][len(log.Topics[1])-40:], To: strings.ToLower(toAddress), Amount: amount,
		})
	}
	return events, nil
}

func (cm *CryptoMonitor) scanUSDCLogShard(ctx context.Context, network NetworkConfig, from, to int64, transferTopic string, destinationTopics []string) ([]rpcLog, error) {
	var logs []rpcLog
	err := cm.rpc.Call(ctx, network, "eth_getLogs", []any{map[string]any{
		"fromBlock": fmt.Sprintf("0x%x", from), "toBlock": fmt.Sprintf("0x%x", to),
		"address": network.USDCContract, "topics": []any{transferTopic, nil, destinationTopics},
	}}, &logs)
	if err == nil {
		return logs, nil
	}
	if len(destinationTopics) <= 1 {
		return nil, err
	}
	middle := len(destinationTopics) / 2
	left, leftErr := cm.scanUSDCLogShard(ctx, network, from, to, transferTopic, destinationTopics[:middle])
	if leftErr != nil {
		return nil, leftErr
	}
	right, rightErr := cm.scanUSDCLogShard(ctx, network, from, to, transferTopic, destinationTopics[middle:])
	if rightErr != nil {
		return nil, rightErr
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
	if to >= safeHead {
		cm.noteCaughtUp(network, time.Now())
	}
	return nil
}

func (cm *CryptoMonitor) rewindScanCursor(ctx context.Context, network string, block int64) error {
	return database.WithRetryablePostgresTx(ctx, cm.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		if err := queries.MarkCryptoDepositsReorgedFromBlock(ctx, purserdb.MarkCryptoDepositsReorgedFromBlockParams{Network: network, BlockNumber: block}); err != nil {
			return err
		}
		return queries.RewindCryptoScanCursor(ctx, purserdb.RewindCryptoScanCursorParams{BlockNumber: block, Network: network})
	})
}

// verifyRPCChainID refuses an endpoint that serves another chain than the
// network it is configured for. Deposit addresses derive from one HD key and
// are identical on every chain, so a testnet endpoint behind a mainnet name
// would credit testnet transfers. A matching endpoint is remembered until the
// configured endpoint changes.
func (cm *CryptoMonitor) verifyRPCChainID(ctx context.Context, network NetworkConfig) error {
	endpoint := network.GetRPCEndpointWithDefault()
	if endpoint != "" && cm.verifiedChainEndpoints[network.Name] == endpoint {
		return nil
	}
	var value string
	if err := cm.rpc.Call(ctx, network, "eth_chainId", []any{}, &value); err != nil {
		return err
	}
	chainID, ok := new(big.Int).SetString(strings.TrimPrefix(strings.ToLower(value), "0x"), 16)
	if !ok {
		return fmt.Errorf("RPC returned no usable chain id %q", value)
	}
	if !chainID.IsInt64() || chainID.Int64() != network.ChainID {
		return fmt.Errorf("RPC endpoint chain id mismatch: serves %s, %s is %d", chainID, network.Name, network.ChainID)
	}
	if cm.verifiedChainEndpoints == nil {
		cm.verifiedChainEndpoints = map[string]string{}
	}
	cm.verifiedChainEndpoints[network.Name] = endpoint
	return nil
}

func (cm *CryptoMonitor) rpcBlockNumber(ctx context.Context, network NetworkConfig) (int64, error) {
	var value string
	if err := cm.rpc.Call(ctx, network, "eth_blockNumber", []any{}, &value); err != nil {
		return 0, err
	}
	return parseHexInt64(value), nil
}

func (cm *CryptoMonitor) rpcBlockByNumber(ctx context.Context, network NetworkConfig, number int64, transactions bool) (*rpcBlock, error) {
	if !transactions {
		var header rpcBlockHeader
		if err := cm.rpc.Call(ctx, network, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", number), false}, &header); err != nil {
			return nil, err
		}
		if header.Hash == "" {
			return nil, fmt.Errorf("block %d is unavailable", number)
		}
		return &rpcBlock{Number: header.Number, Hash: header.Hash}, nil
	}
	var block rpcBlock
	if err := cm.rpc.Call(ctx, network, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", number), transactions}, &block); err != nil {
		return nil, err
	}
	if block.Hash == "" {
		return nil, fmt.Errorf("block %d is unavailable", number)
	}
	return &block, nil
}

func (cm *CryptoMonitor) rpcBlocksByNumber(ctx context.Context, network NetworkConfig, from, to int64, transactions bool) ([]rpcBlock, error) {
	if from < 0 || to < from || to-from+1 > cryptoScanBatchBlocks {
		return nil, fmt.Errorf("invalid RPC block batch %d..%d", from, to)
	}
	if from == to {
		block, err := cm.rpcBlockByNumber(ctx, network, from, transactions)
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
	if err := cm.rpc.BatchCall(ctx, network, calls); err != nil {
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
	err := purserdb.New(cm.db).RecordCryptoScannerCaughtUp(ctx, purserdb.RecordCryptoScannerCaughtUpParams{
		SafeHeadBlock: sql.NullInt64{Int64: safeHead, Valid: true}, Network: network,
	})
	if err == nil {
		cm.noteCaughtUp(network, time.Now())
	}
	return err
}

// noteCaughtUp stamps the network's caught-up gauge. The first scan of a
// network in this process stamps its start, so a scanner that never catches up
// after a restart ages from then instead of exporting nothing.
func (cm *CryptoMonitor) noteCaughtUp(network string, at time.Time) {
	if cm.metrics != nil && cm.metrics.CryptoScannerCaughtUp != nil {
		cm.metrics.CryptoScannerCaughtUp.WithLabelValues(network).Set(float64(at.Unix()))
	}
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
	parsed := new(big.Int)
	if _, ok := parsed.SetString(strings.TrimPrefix(value, "0x"), 16); !ok {
		return "", fmt.Errorf("invalid hex quantity")
	}
	return parsed.String(), nil
}

func isZeroHex(value string) bool {
	parsed, err := hexQuantityToDecimal(value)
	return err != nil || parsed == "0"
}

func (cm *CryptoMonitor) allocateConfirmedDepositEvents(ctx context.Context) {
	rows, err := purserdb.New(cm.db).ListConfirmedCryptoDepositAllocations(ctx)
	if err != nil {
		cm.logger.WithError(err).Warn("Failed to load confirmed crypto deposit events")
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
