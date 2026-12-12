package handlers

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// errRPCQuorum marks a chain read on which too few configured endpoints
// answered, or too few of the answers agreed, to act on it.
var errRPCQuorum = errors.New("no RPC quorum")

// rpcQuorumSize is how many endpoints must return the same answer before the
// deposit scanner acts on it: a strict majority, which is at least two once
// two or more endpoints are configured.
func rpcQuorumSize(endpoints int) int {
	if endpoints <= 1 {
		return 1
	}
	return endpoints/2 + 1
}

func chainEndpointKey(network NetworkConfig, endpoint string) string {
	return network.Name + " " + endpoint
}

// chainEndpoints returns the configured endpoints of the network that serve
// its chain, and how many of them must agree. The quorum size is taken from
// every configured endpoint, so an endpoint on another chain counts against
// agreement instead of shrinking what agreement means. Deposit addresses
// derive from one HD key and are identical on every chain, so a testnet
// endpoint behind a mainnet name would otherwise report testnet transfers.
// A matching endpoint is not asked again until the configured endpoints
// change; a mismatch is logged once and re-checked every call. With one
// endpoint configured its own refusal is returned.
func (cm *CryptoMonitor) chainEndpoints(ctx context.Context, network NetworkConfig) ([]string, int, error) {
	configured := network.GetRPCEndpoints()
	if len(configured) == 0 {
		return nil, 0, fmt.Errorf("no RPC endpoint configured for network %s", network.Name)
	}
	need := rpcQuorumSize(len(configured))
	verified := make([]string, 0, len(configured))
	var refusal error
	for _, endpoint := range configured {
		err := cm.verifyEndpointChainID(ctx, network, endpoint)
		if err == nil {
			verified = append(verified, endpoint)
			continue
		}
		if refusal == nil {
			refusal = err
		}
	}
	if len(verified) >= need {
		return verified, need, nil
	}
	if len(configured) == 1 {
		return nil, need, refusal
	}
	return nil, need, fmt.Errorf("%w on %s: %d of %d endpoints serve chain %d, %d needed; first refusal: %w",
		errRPCQuorum, network.Name, len(verified), len(configured), network.ChainID, need, refusal)
}

func (cm *CryptoMonitor) verifyEndpointChainID(ctx context.Context, network NetworkConfig, endpoint string) error {
	key := chainEndpointKey(network, endpoint)
	if cm.verifiedChainEndpoints[key] {
		return nil
	}
	var value string
	if err := cm.rpc.CallEndpoint(ctx, endpoint, "eth_chainId", []any{}, &value); err != nil {
		return err
	}
	chainID, ok := new(big.Int).SetString(strings.TrimPrefix(strings.ToLower(value), "0x"), 16)
	if !ok {
		return fmt.Errorf("RPC returned no usable chain id %q", value)
	}
	if !chainID.IsInt64() || chainID.Int64() != network.ChainID {
		if !cm.chainMismatchLogged[key] && cm.logger != nil {
			if cm.chainMismatchLogged == nil {
				cm.chainMismatchLogged = map[string]bool{}
			}
			cm.chainMismatchLogged[key] = true
			cm.logger.WithFields(logging.Fields{
				"network": network.Name, "endpoint_index": endpointIndex(network, endpoint), "served_chain_id": chainID.String(),
			}).Warn("Excluding crypto RPC endpoint that serves another chain")
		}
		return fmt.Errorf("RPC endpoint chain id mismatch: serves %s, %s is %d", chainID, network.Name, network.ChainID)
	}
	if cm.verifiedChainEndpoints == nil {
		cm.verifiedChainEndpoints = map[string]bool{}
	}
	cm.verifiedChainEndpoints[key] = true
	delete(cm.chainMismatchLogged, key)
	return nil
}

// endpointIndex identifies an endpoint in logs by its position in the
// network's endpoint list; endpoint URLs can carry provider API keys.
func endpointIndex(network NetworkConfig, endpoint string) int {
	for index, candidate := range network.GetRPCEndpoints() {
		if candidate == endpoint {
			return index
		}
	}
	return -1
}

// verifyRPCChainID refuses to scan a network unless enough of its configured
// endpoints serve its chain to form a quorum.
func (cm *CryptoMonitor) verifyRPCChainID(ctx context.Context, network NetworkConfig) error {
	_, _, err := cm.chainEndpoints(ctx, network)
	return err
}

// quorumRead runs read against every chain-verified endpoint of the network
// at once and returns the answer that a quorum of the configured endpoints
// produced, compared by key. With one endpoint configured it returns that
// endpoint's answer and error unchanged.
func quorumRead[T any](ctx context.Context, cm *CryptoMonitor, network NetworkConfig, what string, read func(context.Context, string) (T, error), key func(T) string) (T, error) {
	var zero T
	endpoints, need, err := cm.chainEndpoints(ctx, network)
	if err != nil {
		return zero, err
	}
	if need == 1 && len(endpoints) == 1 {
		return read(ctx, endpoints[0])
	}
	type answer struct {
		value T
		err   error
	}
	answers := make([]answer, len(endpoints))
	var wg sync.WaitGroup
	for index, endpoint := range endpoints {
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := read(ctx, endpoint)
			answers[index] = answer{value: value, err: err}
		}()
	}
	wg.Wait()

	counts := map[string]int{}
	first := map[string]T{}
	var failures []error
	for _, item := range answers {
		if item.err != nil {
			failures = append(failures, item.err)
			continue
		}
		k := key(item.value)
		if counts[k] == 0 {
			first[k] = item.value
		}
		counts[k]++
	}
	if len(counts) > 1 {
		cryptoRPCDisagreements.Inc()
	}
	best := 0
	for k, count := range counts {
		if count >= need {
			return first[k], nil
		}
		best = max(best, count)
	}
	detail := ""
	if len(failures) > 0 {
		detail = fmt.Sprintf("; first failure: %v", failures[0])
	}
	return zero, fmt.Errorf("%w for %s on %s: %d of %d chain-verified endpoints agree, %d needed, %d distinct answers, %d failed%s",
		errRPCQuorum, what, network.Name, best, len(endpoints), need, len(counts), len(failures), detail)
}

// quorumFinalityHead resolves the finalized block the deposit scanner may act
// on. Each endpoint reports its own consensus-labelled finalized head; the
// scanner takes the highest block number that a quorum of endpoints has
// finalized and then requires a quorum to agree on that block's hash.
func (cm *CryptoMonitor) quorumFinalityHead(ctx context.Context, network NetworkConfig) (FinalityHead, error) {
	endpoints, need, err := cm.chainEndpoints(ctx, network)
	if err != nil {
		return FinalityHead{}, err
	}
	if need == 1 && len(endpoints) == 1 {
		return cm.endpointFinalityHead(ctx, endpoints[0])
	}
	heads := make([]FinalityHead, len(endpoints))
	errs := make([]error, len(endpoints))
	var wg sync.WaitGroup
	for index, endpoint := range endpoints {
		wg.Add(1)
		go func() {
			defer wg.Done()
			heads[index], errs[index] = cm.endpointFinalityHead(ctx, endpoint)
		}()
	}
	wg.Wait()
	numbers := make([]int64, 0, len(endpoints))
	var firstErr error
	for index, err := range errs {
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		numbers = append(numbers, heads[index].Number)
	}
	if len(numbers) < need {
		return FinalityHead{}, fmt.Errorf("%w for finalized head on %s: %d of %d chain-verified endpoints answered, %d needed; first failure: %w",
			errRPCQuorum, network.Name, len(numbers), len(endpoints), need, firstErr)
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] > numbers[j] })
	number := numbers[need-1]
	block, err := cm.rpcBlockByNumber(ctx, network, number, false)
	if err != nil {
		return FinalityHead{}, err
	}
	return FinalityHead{Number: number, Hash: block.Hash, Tag: "finalized"}, nil
}

func (cm *CryptoMonitor) endpointFinalityHead(ctx context.Context, endpoint string) (FinalityHead, error) {
	if cm.rpc == nil {
		return FinalityHead{}, fmt.Errorf("RPC client unavailable")
	}
	const tag = "finalized"
	var block rpcBlockHeader
	if err := cm.rpc.CallEndpoint(ctx, endpoint, "eth_getBlockByNumber", []any{tag, false}, &block); err != nil {
		return FinalityHead{}, fmt.Errorf("resolve %s head: %w", tag, err)
	}
	number := parseHexInt64(block.Number)
	if number <= 0 || len(block.Hash) != 66 || !strings.HasPrefix(block.Hash, "0x") {
		return FinalityHead{}, fmt.Errorf("RPC returned no usable %s head", tag)
	}
	return FinalityHead{Number: number, Hash: block.Hash, Tag: tag}, nil
}

// warnSingleRPCEndpoints logs each deposit network whose scanner has only one
// endpoint to check chain facts against.
func (cm *CryptoMonitor) warnSingleRPCEndpoints(networks []NetworkConfig) {
	for _, network := range networks {
		if len(network.GetRPCEndpoints()) == 1 {
			cm.logger.WithField("network", network.Name).WithField("setting", network.RPCEndpointsEnv()).
				Warn("Crypto deposit scanner trusts a single RPC endpoint; list several independent endpoints so one provider cannot report a deposit on its own")
		}
	}
}
