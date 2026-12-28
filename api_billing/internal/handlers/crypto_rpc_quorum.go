package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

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

// endpointAnswer is what one configured endpoint answered to a read.
type endpointAnswer[T any] struct {
	value T
	err   error
}

// lateAnswerGrace is how long the endpoints a decision does not need may still
// answer. The finalized head waits this long for a higher one; a quorum read
// has returned by then and only counts late answers that disagree.
const lateAnswerGrace = 2 * time.Second

// askEndpoints runs read against every configured endpoint of the network at
// once and returns the channel their answers arrive on, one per endpoint.
// Canceling ctx ends the reads that are still running.
//
// Each endpoint first shows that it serves the network's chain, and one that
// does not answers with that refusal. Callers take the quorum size from every
// configured endpoint, so an endpoint on another chain counts against agreement
// instead of shrinking what agreement means. Deposit addresses derive from one
// HD key and are identical on every chain, so a testnet endpoint behind a
// mainnet name would otherwise report testnet transfers.
func askEndpoints[T any](ctx context.Context, cm *CryptoMonitor, network NetworkConfig, endpoints []string, read func(context.Context, string) (T, error)) <-chan endpointAnswer[T] {
	answers := make(chan endpointAnswer[T], len(endpoints))
	for _, endpoint := range endpoints {
		go func() {
			var answer endpointAnswer[T]
			if answer.err = cm.verifyEndpointChainID(ctx, network, endpoint); answer.err == nil {
				answer.value, answer.err = read(ctx, endpoint)
			}
			answers <- answer
		}()
	}
	return answers
}

// configuredEndpoints returns the network's endpoints and how many of them must agree.
func configuredEndpoints(network NetworkConfig) ([]string, int, error) {
	endpoints := network.GetRPCEndpoints()
	if len(endpoints) == 0 {
		return nil, 0, fmt.Errorf("no RPC endpoint configured for network %s", network.Name)
	}
	return endpoints, rpcQuorumSize(len(endpoints)), nil
}

// verifyEndpointChainID checks that the endpoint serves the network's chain. A
// matching endpoint is not asked again until the configured endpoints change; a
// mismatch is logged once and re-checked every call.
func (cm *CryptoMonitor) verifyEndpointChainID(ctx context.Context, network NetworkConfig, endpoint string) error {
	key := chainEndpointKey(network, endpoint)
	cm.mu.Lock()
	verified := cm.verifiedChainEndpoints[key]
	cm.mu.Unlock()
	if verified {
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
	cm.mu.Lock()
	defer cm.mu.Unlock()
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
	_, err := quorumRead(ctx, cm, network, fmt.Sprintf("chain %d", network.ChainID),
		func(context.Context, string) (struct{}, error) { return struct{}{}, nil },
		func(struct{}) string { return "" })
	return err
}

// quorumRead runs read against every configured endpoint of the network at once
// and returns an answer as soon as a quorum of them produced it, compared by
// key. An endpoint that is slow or silent delays the answer only when the
// quorum needs it. With one endpoint configured quorumRead returns that
// endpoint's answer and error unchanged.
func quorumRead[T any](ctx context.Context, cm *CryptoMonitor, network NetworkConfig, what string, read func(context.Context, string) (T, error), key func(T) string) (T, error) {
	var zero T
	endpoints, need, err := configuredEndpoints(network)
	if err != nil {
		return zero, err
	}
	readCtx, cancel := context.WithCancel(ctx)
	answers := askEndpoints(readCtx, cm, network, endpoints, read)
	if len(endpoints) == 1 {
		defer cancel()
		answer := <-answers
		return answer.value, answer.err
	}

	counts := map[string]int{}
	best := 0
	var failures []error
	for received := 1; received <= len(endpoints); received++ {
		answer := <-answers
		if answer.err != nil {
			failures = append(failures, answer.err)
			continue
		}
		k := key(answer.value)
		counts[k]++
		best = max(best, counts[k])
		if counts[k] >= need {
			go func() {
				defer cancel()
				countLateDisagreement(answers, len(endpoints)-received, counts, key)
			}()
			return answer.value, nil
		}
	}
	cancel()
	if len(counts) > 1 {
		cryptoRPCDisagreements.Inc()
	}
	detail := ""
	if len(failures) > 0 {
		detail = fmt.Sprintf("; first failure: %v", failures[0])
	}
	return zero, fmt.Errorf("%w for %s on %s: %d of %d endpoints agree, %d needed, %d distinct answers, %d failed%s",
		errRPCQuorum, what, network.Name, best, len(endpoints), need, len(counts), len(failures), detail)
}

// countLateDisagreement counts a quorum read on which the endpoints did not all
// give the same answer, including the ones that answer within lateAnswerGrace
// after the quorum was reached.
func countLateDisagreement[T any](answers <-chan endpointAnswer[T], outstanding int, counts map[string]int, key func(T) string) {
	grace := time.NewTimer(lateAnswerGrace)
	defer grace.Stop()
	for ; outstanding > 0 && len(counts) == 1; outstanding-- {
		select {
		case answer := <-answers:
			if answer.err == nil {
				counts[key(answer.value)]++
			}
		case <-grace.C:
			return
		}
	}
	if len(counts) > 1 {
		cryptoRPCDisagreements.Inc()
	}
}

// quorumFinalityHead resolves the finalized block the deposit scanner may act
// on. Each endpoint reports its own consensus-labelled finalized head; the
// scanner takes the highest block number that a quorum of endpoints has
// finalized and then requires a quorum to agree on that block's hash. Once a
// quorum answered, the others get lateAnswerGrace, so an endpoint that lags
// behind but answers first does not hold the head back.
func (cm *CryptoMonitor) quorumFinalityHead(ctx context.Context, network NetworkConfig) (FinalityHead, error) {
	endpoints, need, err := configuredEndpoints(network)
	if err != nil {
		return FinalityHead{}, err
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := askEndpoints(readCtx, cm, network, endpoints, cm.endpointFinalityHead)
	if len(endpoints) == 1 {
		answer := <-answers
		return answer.value, answer.err
	}
	numbers := make([]int64, 0, len(endpoints))
	var firstErr error
	var grace <-chan time.Time
collect:
	for range endpoints {
		select {
		case answer := <-answers:
			if answer.err != nil {
				firstErr = cmp.Or(firstErr, answer.err)
				continue
			}
			numbers = append(numbers, answer.value.Number)
			if len(numbers) == need {
				grace = time.After(lateAnswerGrace)
			}
		case <-grace:
			break collect
		}
	}
	if len(numbers) < need {
		return FinalityHead{}, fmt.Errorf("%w for finalized head on %s: %d of %d endpoints answered, %d needed; first failure: %w",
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
