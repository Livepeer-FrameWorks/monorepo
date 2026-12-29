package handlers

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"
)

const (
	cryptoScanMinStepBlocks = int64(10)

	// A network whose endpoint refuses requests for their rate is left alone for
	// cryptoScanBackoffFirst, doubled each time it happens again before the scan
	// got any further, up to cryptoScanBackoffMax. The checks behind the scan
	// wait by the same steps, each on its own.
	cryptoScanBackoffFirst = 20 * time.Second
	cryptoScanBackoffMax   = 5 * time.Minute

	// An endpoint that accepted this many eth_getLogs calls in a row at its
	// known limit is tried with twice as many blocks.
	logSpanGrowAfter = 16
	// A step covers at most this many eth_getLogs calls per address shard.
	logCallsPerStep = 20

	// cryptoCheckBudget is how long a check behind the scan may take in one
	// tick, because the network's next scan starts after it.
	cryptoCheckBudget = 10 * time.Second
)

// rateBackoff is how long a kind of read leaves a network's endpoints alone.
type rateBackoff struct {
	retryAt time.Time
	backoff time.Duration
}

func (b *rateBackoff) waiting(now time.Time) bool { return now.Before(b.retryAt) }

// extend starts the next wait: longer than the last one, and as long as the
// endpoint asked for within cryptoScanBackoffMax.
func (b *rateBackoff) extend(asked time.Duration, now time.Time) {
	b.backoff = min(max(2*b.backoff, cryptoScanBackoffFirst), cryptoScanBackoffMax)
	b.retryAt = now.Add(min(max(b.backoff, asked), cryptoScanBackoffMax))
}

// endCheck makes a check behind the scan wait after a rate limit or a timeout.
// Without a wait after a timeout every scan would start that much later.
func (b *rateBackoff) endCheck(err error, now time.Time) {
	asked, limited := rateLimitOf(err)
	if limited || errors.Is(err, context.DeadlineExceeded) {
		b.extend(asked, now)
		return
	}
	b.backoff = 0
}

// postponed holds, by key, until when a check behind the scan leaves out what
// it failed for, so that the same failures do not take every tick.
type postponed map[string]time.Time

// skip returns the keys still left out and forgets the others.
func (p postponed) skip(now time.Time) []string {
	keys := make([]string, 0, len(p))
	for key, until := range p {
		if now.Before(until) {
			keys = append(keys, key)
		} else {
			delete(p, key)
		}
	}
	return keys
}

func (p *postponed) add(key string, until time.Time) {
	if *p == nil {
		*p = postponed{}
	}
	(*p)[key] = until
}

// networkScan is what a network's scan loop remembers between ticks. Losing it
// costs requests, never deposits: the cursor and the database hold everything a
// scan relies on. Only the network's own loop uses it.
type networkScan struct {
	rateBackoff
	// balanceWait and recheckWait pace the native balance check and the recheck
	// of credited deposits, which never make the scan wait.
	balanceWait rateBackoff
	recheckWait rateBackoff
	// unread holds the deposit events whose block the recheck could not read,
	// failedBalances the addresses whose native balance check failed.
	unread         postponed
	failedBalances postponed
	stepBlocks     int64 // largest step; 0 means cryptoScanStepBlocks
	attempted      int64 // blocks in the step that was last begun
	progressed     bool  // this tick committed a step
	atHead         bool  // this tick reached the finalized head
	// skipState makes the next tick read full blocks instead of the state of
	// every address, which the endpoint refused for its request rate.
	skipState bool
	floor     *nativeFloor
	// codeless holds, per address, the nonce at which it was seen to carry no code.
	codeless map[string]int64
}

// nativeFloor is a lower bound of every known address's native balance right
// before block next, together with the nonce it holds for: as long as an
// address's nonce is the recorded one, its balance is at least the recorded one.
type nativeFloor struct {
	next     int64
	lastHash string
	states   map[string]nativeBalanceState
}

func (cm *CryptoMonitor) networkScan(network string) *networkScan {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	scan := cm.scans[network]
	if scan == nil {
		scan = &networkScan{}
		if cm.scans == nil {
			cm.scans = map[string]*networkScan{}
		}
		cm.scans[network] = scan
	}
	return scan
}

func (s *networkScan) stepLimit() int64 {
	if s.stepBlocks == 0 {
		return cryptoScanStepBlocks
	}
	return s.stepBlocks
}

func (s *networkScan) begin() { s.progressed, s.atHead, s.attempted = false, false, 0 }

// committed notes a committed range and raises the floor by its deposits.
func (s *networkScan) committed(from, to int64, lastHash string, events []observedDeposit) {
	s.progressed, s.skipState = true, false
	s.stepBlocks = min(s.stepLimit()*2, cryptoScanStepBlocks)
	if s.floor == nil || s.floor.next != from {
		s.floor = nil
		return
	}
	s.floor.next, s.floor.lastHash = to+1, lastHash
	for _, event := range events {
		state, known := s.floor.states[event.To]
		amount, ok := new(big.Int).SetString(event.Amount, 10)
		if event.Asset != "ETH" || !known || !ok {
			continue
		}
		s.floor.states[event.To] = nativeBalanceState{balance: new(big.Int).Add(state.balance, amount), nonce: state.nonce}
	}
}

// end sets the pace of the next tick from how this one ended. A tick that ran
// into a rate limit makes the network wait. One that was refused or timed out
// before it committed anything makes the next one smaller, so that some step
// fits what the endpoint allows.
func (s *networkScan) end(err error, now time.Time) {
	if err == nil {
		s.backoff = 0
		return
	}
	wait, limited := rateLimitOf(err)
	if !s.progressed && (limited || errors.Is(err, context.DeadlineExceeded)) {
		if s.attempted == 0 {
			s.skipState = cryptoScannerErrorStage(err) == "native_state"
		} else {
			s.stepBlocks = max(s.attempted/2, cryptoScanMinStepBlocks)
		}
	}
	if !limited {
		return
	}
	if s.progressed {
		s.backoff = 0
	}
	s.extend(wait, now)
}

type logSpan struct {
	limit    int64
	accepted int
}

func (cm *CryptoMonitor) logSpan(key string) int64 {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if span := cm.logSpans[key]; span != nil {
		return span.limit
	}
	return cryptoScanStepBlocks
}

func (cm *CryptoMonitor) shrinkLogSpan(key string, blocks int64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.logSpans == nil {
		cm.logSpans = map[string]*logSpan{}
	}
	cm.logSpans[key] = &logSpan{limit: max(blocks, 1)}
}

func (cm *CryptoMonitor) noteLogSpanAccepted(key string, blocks int64) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	span := cm.logSpans[key]
	if span == nil || blocks < span.limit {
		return
	}
	if span.accepted++; span.accepted >= logSpanGrowAfter {
		span.limit, span.accepted = min(span.limit*2, cryptoScanStepBlocks), 0
	}
}

// scanStepBlocks is how many blocks the next step without full blocks covers.
// It follows the log ranges that a quorum of the endpoints accepts, so an
// endpoint with a small limit still commits after a bounded number of calls.
func (cm *CryptoMonitor) scanStepBlocks(network NetworkConfig) int64 {
	endpoints := network.GetRPCEndpoints()
	spans := make([]int64, len(endpoints))
	for index, endpoint := range endpoints {
		spans[index] = cm.logSpan(chainEndpointKey(network, endpoint))
	}
	slices.Sort(spans)
	span := spans[len(spans)-rpcQuorumSize(len(spans))]
	return min(cm.networkScan(network.Name).stepLimit(), max(span*logCallsPerStep, cryptoScanBatchBlocks))
}
