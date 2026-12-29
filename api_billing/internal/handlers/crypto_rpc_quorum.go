package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// errRPCQuorum marks a chain read on which too few configured endpoints
// answered, or too few of the answers agreed, to act on it.
var errRPCQuorum = errors.New("no RPC quorum")

// rpcQuorumSize is how many endpoints must return the same answer before
// Purser acts on it: a strict majority, which is at least two once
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

// rpcQuorumError reports a read without a quorum. It also is a
// context.DeadlineExceeded when an endpoint timed out.
type rpcQuorumError struct {
	message  string
	timedOut bool
	failures []error // of the endpoints that did not answer
	distinct int     // different answers among those that did
}

func (e *rpcQuorumError) Error() string { return e.message }

func (e *rpcQuorumError) Is(target error) bool {
	return target == errRPCQuorum || (e.timedOut && target == context.DeadlineExceeded)
}

// quorumSource is what a quorum read needs of the job that makes it.
type quorumSource struct {
	rpc    *RPCClient
	logger logging.Logger
	chains *chainVerifier
}

// chainVerifier remembers, by chainEndpointKey, which endpoints serve their
// network's chain and for which a mismatch has been logged.
type chainVerifier struct {
	mu             sync.Mutex
	verified       map[string]bool
	mismatchLogged map[string]bool
}

func (cm *CryptoMonitor) quorumSource() quorumSource {
	return quorumSource{rpc: cm.rpc, logger: cm.logger, chains: &cm.chains}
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
func askEndpoints[T any](ctx context.Context, source quorumSource, network NetworkConfig, endpoints []string, read func(context.Context, string) (T, error)) <-chan endpointAnswer[T] {
	answers := make(chan endpointAnswer[T], len(endpoints))
	for _, endpoint := range endpoints {
		go func() {
			var answer endpointAnswer[T]
			if answer.err = source.verifyEndpointChainID(ctx, network, endpoint); answer.err == nil {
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
func (source quorumSource) verifyEndpointChainID(ctx context.Context, network NetworkConfig, endpoint string) error {
	key := chainEndpointKey(network, endpoint)
	source.chains.mu.Lock()
	verified := source.chains.verified[key]
	source.chains.mu.Unlock()
	if verified {
		return nil
	}
	var value string
	if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_chainId", []any{}, &value); err != nil {
		return err
	}
	chainID, ok := new(big.Int).SetString(strings.TrimPrefix(strings.ToLower(value), "0x"), 16)
	if !ok {
		return fmt.Errorf("RPC returned no usable chain id %q", value)
	}
	source.chains.mu.Lock()
	defer source.chains.mu.Unlock()
	if !chainID.IsInt64() || chainID.Int64() != network.ChainID {
		if !source.chains.mismatchLogged[key] && source.logger != nil {
			if source.chains.mismatchLogged == nil {
				source.chains.mismatchLogged = map[string]bool{}
			}
			source.chains.mismatchLogged[key] = true
			source.logger.WithFields(logging.Fields{
				"network": network.Name, "endpoint_index": endpointIndex(network, endpoint), "served_chain_id": chainID.String(),
			}).Warn("Excluding crypto RPC endpoint that serves another chain")
		}
		return fmt.Errorf("RPC endpoint chain id mismatch: serves %s, %s is %d", chainID, network.Name, network.ChainID)
	}
	if source.chains.verified == nil {
		source.chains.verified = map[string]bool{}
	}
	source.chains.verified[key] = true
	delete(source.chains.mismatchLogged, key)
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
	_, err := quorumRead(ctx, cm.quorumSource(), network, fmt.Sprintf("chain %d", network.ChainID),
		func(context.Context, string) (struct{}, error) { return struct{}{}, nil },
		func(struct{}) string { return "" })
	return err
}

// quorumRead runs read against every configured endpoint of the network at once
// and returns an answer as soon as a quorum of them produced it, compared by
// key. An endpoint that is slow or silent delays the answer only when the
// quorum needs it. With one endpoint configured quorumRead returns that
// endpoint's answer and error unchanged.
func quorumRead[T any](ctx context.Context, source quorumSource, network NetworkConfig, what string, read func(context.Context, string) (T, error), key func(T) string) (T, error) {
	var zero T
	endpoints, need, err := configuredEndpoints(network)
	if err != nil {
		return zero, err
	}
	readCtx, cancel := context.WithCancel(ctx)
	answers := askEndpoints(readCtx, source, network, endpoints, read)
	if len(endpoints) == 1 {
		defer cancel()
		answer := <-answers
		return answer.value, answer.err
	}

	counts := map[string]int{}
	var failures []error
	for received := 1; received <= len(endpoints); received++ {
		answer := <-answers
		if answer.err != nil {
			failures = append(failures, answer.err)
			continue
		}
		k := key(answer.value)
		counts[k]++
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
	return zero, newRPCQuorumError(network, what, len(endpoints), need, counts, failures)
}

func newRPCQuorumError(network NetworkConfig, what string, endpoints, need int, counts map[string]int, failures []error) *rpcQuorumError {
	detail := ""
	if len(failures) > 0 {
		detail = fmt.Sprintf("; first failure: %v", failures[0])
	}
	return &rpcQuorumError{
		message: fmt.Sprintf("%v for %s on %s: %d of %d endpoints agree, %d needed, %d distinct answers, %d failed%s",
			errRPCQuorum, what, network.Name, mostVotes(counts), endpoints, need, len(counts), len(failures), detail),
		timedOut: slices.ContainsFunc(failures, func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }),
		failures: failures,
		distinct: len(counts),
	}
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

// quorumFinalityHead resolves the finalized block that Purser may act on.
// Each endpoint reports its own consensus-labelled finalized head; the result
// is the highest block number that a quorum of endpoints has finalized, once a
// quorum also agrees on that block's hash. Once a
// quorum answered, the others get lateAnswerGrace, so an endpoint that lags
// behind but answers first does not hold the head back.
func quorumFinalityHead(ctx context.Context, source quorumSource, network NetworkConfig) (FinalityHead, error) {
	endpoints, _, err := configuredEndpoints(network)
	if err != nil {
		return FinalityHead{}, err
	}
	if len(endpoints) == 1 {
		if chainErr := source.verifyEndpointChainID(ctx, network, endpoints[0]); chainErr != nil {
			return FinalityHead{}, chainErr
		}
		return source.endpointFinalityHead(ctx, endpoints[0])
	}
	number, err := quorumHeight(ctx, source, network, "finalized head", func(ctx context.Context, endpoint string) (int64, error) {
		head, headErr := source.endpointFinalityHead(ctx, endpoint)
		return head.Number, headErr
	})
	if err != nil {
		return FinalityHead{}, err
	}
	block, err := quorumBlock(ctx, source, network, number, false)
	if err != nil {
		return FinalityHead{}, err
	}
	return FinalityHead{Number: number, Hash: block.Hash, Tag: "finalized"}, nil
}

// quorumLatestBlock returns the highest latest block a quorum has reached.
func quorumLatestBlock(ctx context.Context, source quorumSource, network NetworkConfig) (int64, error) {
	return quorumHeight(ctx, source, network, "latest head", func(ctx context.Context, endpoint string) (int64, error) {
		var value string
		if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_blockNumber", []any{}, &value); err != nil {
			return 0, err
		}
		return parseRPCInt64(value)
	})
}

// quorumHeight returns the highest block number that a quorum of the endpoints
// has reached.
func quorumHeight(ctx context.Context, source quorumSource, network NetworkConfig, what string, read func(context.Context, string) (int64, error)) (int64, error) {
	endpoints, need, err := configuredEndpoints(network)
	if err != nil {
		return 0, err
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := askEndpoints(readCtx, source, network, endpoints, read)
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
			numbers = append(numbers, answer.value)
			if len(numbers) == need {
				grace = time.After(lateAnswerGrace)
			}
		case <-grace:
			break collect
		}
	}
	if len(numbers) < need {
		return 0, fmt.Errorf("%w for %s on %s: %d of %d endpoints answered, %d needed; first failure: %w",
			errRPCQuorum, what, network.Name, len(numbers), len(endpoints), need, firstErr)
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] > numbers[j] })
	return numbers[need-1], nil
}

func (cm *CryptoMonitor) quorumFinalityHead(ctx context.Context, network NetworkConfig) (FinalityHead, error) {
	return quorumFinalityHead(ctx, cm.quorumSource(), network)
}

func (source quorumSource) endpointFinalityHead(ctx context.Context, endpoint string) (FinalityHead, error) {
	if source.rpc == nil {
		return FinalityHead{}, fmt.Errorf("RPC client unavailable")
	}
	const tag = "finalized"
	var block rpcBlockHeader
	if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_getBlockByNumber", []any{tag, false}, &block); err != nil {
		return FinalityHead{}, fmt.Errorf("resolve %s head: %w", tag, err)
	}
	number, err := parseRPCInt64(block.Number)
	if err != nil || number == 0 || len(block.Hash) != 66 || !strings.HasPrefix(block.Hash, "0x") {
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
