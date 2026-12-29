package handlers

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"
)

// Full blocks are only needed to find native transfers to known addresses, and
// reading all of them is by far the largest cost of a scan. A deposit address
// is a plain account whose key only signs Purser's own sweeps, so its state
// shows whether anything arrived:
//
//   - Its nonce rises with every transaction it sends and with every EIP-7702
//     authorization it signs, and never falls.
//   - While the nonce stays the same and the account carries no code, nothing
//     can lower its balance.
//
// So if an address has at a later block the nonce and the balance that it had
// (at least) before a range, no block in between moved native value to it. The
// balance before the range is the floor: the last checked balance plus every
// transfer recorded since. The later state is read once at the finalized head,
// which every endpoint serves, and covers all blocks up to it.
//
// An address that fails this test is narrowed down by halving the range with
// state from inside it. Where the endpoints no longer keep that state, or an
// account carries code, the blocks themselves are read.

// errNativeBlocksNeeded means account state cannot settle which blocks hold a
// native transfer.
var errNativeBlocksNeeded = errors.New("native transfers need full blocks")

// nativeStateBatchAddresses keeps a state batch, with two calls per address and
// one for the block, below the 30 calls that public endpoints accept at once.
const nativeStateBatchAddresses = 14

// nativeLeafBlocks is the range below which reading the blocks costs less than
// halving it further.
const nativeLeafBlocks = int64(8)

// nativeHead is the state of every known address at the finalized head of one
// tick.
type nativeHead struct {
	block FinalityHead
	// states is nil when this tick reads full blocks for every address.
	states map[string]nativeBalanceState
	// blocksOnly is set once state from before the head did not settle an address.
	blocksOnly bool
}

func (state nativeBalanceState) equal(other nativeBalanceState) bool {
	return state.nonce == other.nonce && state.balance.Cmp(other.balance) == 0
}

// readNativeHead prepares the native part of one tick that scans from next to
// the finalized head: it loads the floor and reads the state at the head. When
// the few blocks left cost less than the state of all addresses, or the
// endpoints do not serve the state, the tick reads full blocks.
func (cm *CryptoMonitor) readNativeHead(ctx context.Context, network NetworkConfig, finality FinalityHead, next int64, previousHash string, addresses map[string]struct{}) (*nativeHead, error) {
	head := &nativeHead{block: finality}
	if len(addresses) == 0 {
		return head, nil
	}
	scan := cm.networkScan(network.Name)
	if err := cm.loadNativeFloor(ctx, network.Name, scan, next, previousHash, addresses); err != nil {
		return nil, fmt.Errorf("load native floor: %w", err)
	}
	if scan.skipState || int64(2*len(addresses)) >= finality.Number-next+1 {
		return head, nil
	}
	states, hash, err := cm.nativeStates(ctx, network, sortedAddresses(addresses), finality.Number)
	if errors.Is(err, errNativeBlocksNeeded) {
		return head, nil
	}
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(hash, finality.Hash) {
		return nil, fmt.Errorf("block %d is %s in the state read and %s as the finalized head", finality.Number, hash, finality.Hash)
	}
	head.states = states
	return head, nil
}

// loadNativeFloor makes scan.floor hold every address right before block next.
// The floor kept from the last tick is used when the cursor still stands on the
// block it was made for.
func (cm *CryptoMonitor) loadNativeFloor(ctx context.Context, network string, scan *networkScan, next int64, previousHash string, addresses map[string]struct{}) error {
	kept := scan.floor
	if kept != nil && (previousHash == "" || kept.next != next || !strings.EqualFold(kept.lastHash, previousHash)) {
		kept = nil
	}
	if kept != nil {
		complete := true
		for address := range addresses {
			if _, ok := kept.states[address]; !ok {
				complete = false
				break
			}
		}
		if complete {
			return nil
		}
	}
	scan.floor = nil
	if kept == nil {
		scan.codeless = nil
	}
	rows, err := purserdb.New(cm.db).ListCryptoNativeFloors(ctx, purserdb.ListCryptoNativeFloorsParams{Network: network, NextBlock: next})
	if err != nil {
		return err
	}
	floor := &nativeFloor{next: next, lastHash: previousHash, states: make(map[string]nativeBalanceState, len(rows))}
	for _, row := range rows {
		balance, ok := new(big.Int).SetString(row.BalanceBaseUnits, 10)
		if !ok {
			return fmt.Errorf("unreadable native balance %q", row.BalanceBaseUnits)
		}
		floor.states[row.WalletAddress] = nativeBalanceState{balance: balance, nonce: row.Nonce}
	}
	if kept != nil {
		for address, state := range kept.states {
			floor.states[address] = state
		}
	}
	for address := range addresses {
		if _, ok := floor.states[address]; !ok {
			return fmt.Errorf("deposit address %s has no native floor", address)
		}
	}
	scan.floor = floor
	return nil
}

func sortedAddresses(addresses map[string]struct{}) []string {
	sorted := make([]string, 0, len(addresses))
	for address := range addresses {
		sorted = append(sorted, address)
	}
	slices.Sort(sorted)
	return sorted
}

// scanStep commits the next step from next toward the finalized head and
// returns the last block it covered.
func (cm *CryptoMonitor) scanStep(ctx context.Context, network NetworkConfig, next int64, head *nativeHead, addresses map[string]struct{}) (int64, error) {
	safeHead := head.block.Number
	scan := cm.networkScan(network.Name)
	var unproven []string
	if len(addresses) > 0 {
		if head.states == nil {
			return cm.scanBatch(ctx, network, next, safeHead, addresses)
		}
		var err error
		unproven, err = cm.unprovenAddresses(ctx, network, sortedAddresses(addresses), scan.floor.states, head.states, safeHead)
		if errors.Is(err, errNativeBlocksNeeded) {
			head.blocksOnly = true
		} else if err != nil {
			return 0, newCryptoScannerError("native_state", err)
		}
		if head.blocksOnly && (err != nil || len(unproven) > 0) {
			return cm.scanBatch(ctx, network, next, safeHead, addresses)
		}
	}

	end := min(next+cm.scanStepBlocks(network)-1, safeHead)
	scan.attempted = end - next + 1
	native, endStates, err := cm.locateNativeTransfers(ctx, network, next, end, unproven, scan.floor, head, addresses)
	if errors.Is(err, errNativeBlocksNeeded) {
		head.blocksOnly = true
		return cm.scanBatch(ctx, network, next, safeHead, addresses)
	}
	if err != nil {
		return 0, err
	}
	batch, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("USDC transfers in %d..%d", next, end),
		func(ctx context.Context, endpoint string) (scannedBatch, error) {
			return cm.scanEndpointLogs(ctx, endpoint, network, next, end, addresses)
		},
		func(batch scannedBatch) string { return batch.key })
	if err != nil {
		return 0, quorumStageError(err)
	}
	if err := cm.commitScanBatch(ctx, network.Name, next, end, safeHead, batch.lastHash, append(batch.events, native...)); err != nil {
		return 0, newCryptoScannerError("batch_commit", err)
	}
	if end == safeHead {
		endStates = head.states
	}
	if scan.floor != nil {
		for address, state := range endStates {
			scan.floor.states[address] = state
		}
	}
	return end, nil
}

// quorumStageError gives a failed quorum read of transfers its scanner stage;
// a single endpoint's error already carries one.
func quorumStageError(err error) error {
	var scanErr *cryptoScannerError
	if errors.As(err, &scanErr) {
		return err
	}
	return newCryptoScannerError("deposit_quorum", err)
}

// scanEndpointLogs reads the USDC transfers in from..to and then the hash of
// the range's last block, which fixes the history the transfers belong to.
func (cm *CryptoMonitor) scanEndpointLogs(ctx context.Context, endpoint string, network NetworkConfig, from, to int64, addresses map[string]struct{}) (scannedBatch, error) {
	var events []observedDeposit
	if len(addresses) > 0 {
		var err error
		if events, err = cm.scanUSDCLogs(ctx, endpoint, network, from, to, addresses); err != nil {
			return scannedBatch{}, newCryptoScannerError("usdc_logs", err)
		}
	}
	block, err := cm.quorumSource().endpointBlockByNumber(ctx, endpoint, to, false)
	if err != nil {
		return scannedBatch{}, newCryptoScannerError("range_head", err)
	}
	return scannedBatch{lastHash: block.Hash, events: events, key: strings.ToLower(block.Hash) + "#" + depositsKey(events)}, nil
}

// unprovenAddresses returns the addresses that may have received native value
// between two states of them, the later one read at block. It fails with
// errNativeBlocksNeeded when an account carries code, because then an unchanged
// state proves nothing.
func (cm *CryptoMonitor) unprovenAddresses(ctx context.Context, network NetworkConfig, addresses []string, before, after map[string]nativeBalanceState, block int64) ([]string, error) {
	scan := cm.networkScan(network.Name)
	var unproven, unchecked []string
	for _, address := range addresses {
		state := after[address]
		if !before[address].equal(state) {
			unproven = append(unproven, address)
			continue
		}
		// An account that never sent anything has signed no authorization either,
		// so it has no code. Later the code can only change together with the nonce.
		if nonce, ok := scan.codeless[address]; state.nonce > 0 && (!ok || nonce != state.nonce) {
			unchecked = append(unchecked, address)
		}
	}
	if len(unchecked) == 0 {
		return unproven, nil
	}
	codes, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("account code at block %d", block),
		func(ctx context.Context, endpoint string) ([]string, error) {
			return cm.endpointCodes(ctx, endpoint, unchecked, block)
		},
		func(codes []string) string { return strings.ToLower(strings.Join(codes, ",")) })
	if err != nil {
		return nil, nativeStateError(err)
	}
	if scan.codeless == nil {
		scan.codeless = map[string]int64{}
	}
	for index, address := range unchecked {
		if codes[index] != "0x" {
			return nil, errNativeBlocksNeeded
		}
		scan.codeless[address] = after[address].nonce
	}
	return unproven, nil
}

// locateNativeTransfers finds the native transfers in from..to when only the
// unproven addresses can have received any. It also returns those addresses'
// states at to.
func (cm *CryptoMonitor) locateNativeTransfers(ctx context.Context, network NetworkConfig, from, to int64, unproven []string, floor *nativeFloor, head *nativeHead, addresses map[string]struct{}) ([]observedDeposit, map[string]nativeBalanceState, error) {
	if len(unproven) == 0 {
		return nil, nil, nil
	}
	end := head.states
	if to < head.block.Number {
		var err error
		if end, _, err = cm.nativeStates(ctx, network, unproven, to); err != nil {
			return nil, nil, newCryptoScannerError("native_state", err)
		}
	}
	events, err := cm.nativeTransfersBetween(ctx, network, from, to, unproven, floor.states, end, addresses)
	return events, end, err
}

// nativeTransfersBetween halves from..to until every part is either proven
// free of transfers by the states around it or small enough to read its blocks.
// before holds the states right before from, after those at to.
func (cm *CryptoMonitor) nativeTransfersBetween(ctx context.Context, network NetworkConfig, from, to int64, candidates []string, before, after map[string]nativeBalanceState, addresses map[string]struct{}) ([]observedDeposit, error) {
	unproven, err := cm.unprovenAddresses(ctx, network, candidates, before, after, to)
	if err != nil {
		return nil, newCryptoScannerError("native_state", err)
	}
	if len(unproven) == 0 {
		return nil, nil
	}
	if to-from+1 <= max(nativeLeafBlocks, int64(4*len(unproven))) {
		return cm.readNativeTransfers(ctx, network, from, to, addresses)
	}
	middle := from + (to-from)/2
	between, _, err := cm.nativeStates(ctx, network, unproven, middle)
	if err != nil {
		return nil, newCryptoScannerError("native_state", err)
	}
	left, err := cm.nativeTransfersBetween(ctx, network, from, middle, unproven, before, between, addresses)
	if err != nil {
		return nil, err
	}
	right, err := cm.nativeTransfersBetween(ctx, network, middle+1, to, unproven, between, after, addresses)
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

// readNativeTransfers reads the full blocks from..to through the quorum.
func (cm *CryptoMonitor) readNativeTransfers(ctx context.Context, network NetworkConfig, from, to int64, addresses map[string]struct{}) ([]observedDeposit, error) {
	type nativeBlocks struct {
		events []observedDeposit
		key    string
	}
	var events []observedDeposit
	for start := from; start <= to; start += cryptoScanBatchBlocks {
		end := min(start+cryptoScanBatchBlocks-1, to)
		blocks, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("blocks %d..%d", start, end),
			func(ctx context.Context, endpoint string) (nativeBlocks, error) {
				native, hashes, err := cm.endpointNativeTransfers(ctx, endpoint, start, end, addresses)
				return nativeBlocks{events: native, key: strings.Join(hashes, ",") + "#" + depositsKey(native)}, err
			},
			func(blocks nativeBlocks) string { return blocks.key })
		if err != nil {
			return nil, quorumStageError(err)
		}
		events = append(events, blocks.events...)
	}
	return events, nil
}

type endpointStates struct {
	hash   string
	states map[string]nativeBalanceState
}

// nativeStates reads the addresses' balances and nonces at a block, and the
// block's hash, through the quorum. It fails with errNativeBlocksNeeded when
// the endpoints do not serve state of that block.
func (cm *CryptoMonitor) nativeStates(ctx context.Context, network NetworkConfig, addresses []string, block int64) (map[string]nativeBalanceState, string, error) {
	read, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("native state at block %d", block),
		func(ctx context.Context, endpoint string) (endpointStates, error) {
			return cm.endpointNativeStates(ctx, endpoint, addresses, block)
		},
		func(read endpointStates) string {
			var key strings.Builder
			key.WriteString(strings.ToLower(read.hash))
			for _, address := range addresses {
				fmt.Fprintf(&key, "|%s/%d", read.states[address].balance, read.states[address].nonce)
			}
			return key.String()
		})
	if err != nil {
		return nil, "", nativeStateError(err)
	}
	return read.states, read.hash, nil
}

func (cm *CryptoMonitor) endpointNativeStates(ctx context.Context, endpoint string, addresses []string, block int64) (endpointStates, error) {
	read := endpointStates{states: make(map[string]nativeBalanceState, len(addresses))}
	tag := fmt.Sprintf("0x%x", block)
	for group := range slices.Chunk(addresses, nativeStateBatchAddresses) {
		var header rpcBlockHeader
		balances, nonces := make([]string, len(group)), make([]string, len(group))
		calls := []RPCBatchCall{{Method: "eth_getBlockByNumber", Params: []any{tag, false}, Result: &header}}
		for index, address := range group {
			calls = append(calls,
				RPCBatchCall{Method: "eth_getBalance", Params: []any{address, tag}, Result: &balances[index]},
				RPCBatchCall{Method: "eth_getTransactionCount", Params: []any{address, tag}, Result: &nonces[index]})
		}
		if err := cm.rpc.BatchCallEndpoint(ctx, endpoint, calls); err != nil {
			return endpointStates{}, err
		}
		if header.Hash == "" || (read.hash != "" && !strings.EqualFold(read.hash, header.Hash)) {
			return endpointStates{}, fmt.Errorf("block %d changed from %q to %q during a state read", block, read.hash, header.Hash)
		}
		read.hash = header.Hash
		for index, address := range group {
			state, err := parseNativeState(balances[index], nonces[index])
			if err != nil {
				return endpointStates{}, err
			}
			read.states[address] = state
		}
	}
	return read, nil
}

func (cm *CryptoMonitor) endpointCodes(ctx context.Context, endpoint string, addresses []string, block int64) ([]string, error) {
	codes := make([]string, len(addresses))
	for start := 0; start < len(codes); start += 2 * nativeStateBatchAddresses {
		var calls []RPCBatchCall
		for index := start; index < min(start+2*nativeStateBatchAddresses, len(codes)); index++ {
			calls = append(calls, RPCBatchCall{Method: "eth_getCode", Params: []any{addresses[index], fmt.Sprintf("0x%x", block)}, Result: &codes[index]})
		}
		if err := cm.rpc.BatchCallEndpoint(ctx, endpoint, calls); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

// nativeStateError turns a failed state read into errNativeBlocksNeeded when an
// endpoint answered that it does not serve the state, even if others failed in
// other ways: the read of the blocks has its own quorum. Endpoints that
// contradict each other and a rate limit stay errors, because blocks settle
// neither.
func nativeStateError(err error) error {
	var quorum *rpcQuorumError
	if errors.As(err, &quorum) && quorum.distinct > 1 {
		return err
	}
	if _, limited := rateLimitOf(err); limited {
		return err
	}
	for _, failure := range endpointFailures(err) {
		var refusal *rpcError
		if errors.Is(failure, errRPCResultNull) || (errors.As(failure, &refusal) && refusal.code != 0 && !refusal.sizeRefused()) {
			return fmt.Errorf("%w: %w", errNativeBlocksNeeded, err)
		}
	}
	return err
}
