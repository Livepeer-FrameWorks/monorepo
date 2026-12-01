package noderelay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

const (
	// answerLifetime is how long an answer is used without another lookup.
	answerLifetime = 30 * time.Second
	// staleLifetime is how long after a lookup its answer may still be used
	// when newer lookups fail.
	staleLifetime = 10 * time.Minute
	// failureLifetime is the time between lookups of a name that fail.
	failureLifetime = 5 * time.Second

	// A lookup ends before its first caller stops waiting, so that caller
	// learns whether it failed.
	defaultLookupTimeout = 400 * time.Millisecond
	defaultCallerWait    = 500 * time.Millisecond

	// Nodes choose the names, so each of these has a limit.
	maxRunningLookups   = 16
	maxPendingLookups   = 128
	maxCachedHosts      = 1024
	maxAddressesPerHost = 64
)

type lookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// hostCache looks up host names. It stores whole answers, also those without
// any allowed address, so a working lookup always replaces an older answer.
type hostCache struct {
	lookup                    lookupFunc
	now                       func() time.Time
	lookupTimeout, callerWait time.Duration
	slots                     chan struct{}

	mu      sync.Mutex
	entries map[string]*hostEntry
	pending map[string]*hostLookup
}

// hostEntry is guarded by hostCache.mu. Its addresses are replaced and never
// changed, so they can be used without the lock.
type hostEntry struct {
	addresses  []netip.Addr
	answeredAt time.Time // when a lookup last worked
	nextLookup time.Time
	usedAt     time.Time
	turn       uint64
}

// hostLookup is one lookup and the callers that wait for it. entry is set
// before done is closed, and stays nil if the lookup never ran.
type hostLookup struct {
	done  chan struct{}
	entry *hostEntry
}

func newHostCache(lookup lookupFunc, now func() time.Time) *hostCache {
	return &hostCache{
		lookup: lookup, now: now, lookupTimeout: defaultLookupTimeout, callerWait: defaultCallerWait,
		slots:   make(chan struct{}, maxRunningLookups),
		entries: make(map[string]*hostEntry), pending: make(map[string]*hostLookup),
	}
}

// addresses returns the addresses of host, which the caller still has to
// check, and a number that goes up on every use.
func (c *hostCache) addresses(ctx context.Context, host string) ([]netip.Addr, uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	c.mu.Lock()
	now := c.now()
	if entry := c.entries[host]; entry != nil && now.Before(entry.nextLookup) {
		defer c.mu.Unlock()
		return entry.use(now)
	}
	pending := c.pending[host]
	if pending == nil {
		if len(c.pending) >= maxPendingLookups {
			c.mu.Unlock()
			return nil, 0, ErrUnavailable
		}
		pending = &hostLookup{done: make(chan struct{})}
		c.pending[host] = pending
		// Other callers may wait for this lookup too, so it does not end with
		// the context of the caller that started it.
		go c.run(host, pending)
	}
	c.mu.Unlock()

	timer := time.NewTimer(c.callerWait)
	defer timer.Stop()
	select {
	case <-pending.done:
	case <-ctx.Done():
		return nil, 0, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	case <-timer.C:
		// The lookup has not failed yet, so an older answer may not be used.
		return nil, 0, ErrUnavailable
	}
	if pending.entry == nil {
		return nil, 0, ErrUnavailable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return pending.entry.use(c.now())
}

func (c *hostCache) run(host string, pending *hostLookup) {
	ctx, cancel := context.WithTimeout(context.Background(), c.lookupTimeout)
	defer cancel()
	var addresses []netip.Addr
	var err error
	ran := false
	select {
	case c.slots <- struct{}{}:
		ran = true
		addresses, err = c.lookup(ctx, host)
		<-c.slots
	case <-ctx.Done():
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if ran {
		pending.entry = c.record(host, addresses, err)
	}
	delete(c.pending, host)
	close(pending.done)
}

func (c *hostCache) record(host string, addresses []netip.Addr, err error) *hostEntry {
	now := c.now()
	entry := c.entries[host]
	if entry == nil {
		if len(c.entries) >= maxCachedHosts {
			c.evict(now)
		}
		entry = &hostEntry{usedAt: now}
		c.entries[host] = entry
	}
	var dnsError *net.DNSError
	switch {
	case err == nil:
		entry.addresses, entry.answeredAt, entry.nextLookup = cleanAddresses(addresses), now, now.Add(answerLifetime)
	case errors.As(err, &dnsError) && dnsError.IsNotFound && !dnsError.IsTemporary && !dnsError.IsTimeout:
		// DNS answered that there are no addresses.
		entry.addresses, entry.answeredAt, entry.nextLookup = nil, now, now.Add(answerLifetime)
	default:
		entry.nextLookup = now.Add(failureLifetime)
	}
	return entry
}

// evict drops one entry: one without a usable answer if there is any, so that
// names that lead nowhere do not push out answers, and otherwise the one that
// was not used for longest.
func (c *hostCache) evict(now time.Time) {
	var oldest string
	var oldestEntry *hostEntry
	for host, entry := range c.entries {
		if oldestEntry == nil || (oldestEntry.usable(now) && !entry.usable(now)) ||
			(oldestEntry.usable(now) == entry.usable(now) && entry.usedAt.Before(oldestEntry.usedAt)) {
			oldest, oldestEntry = host, entry
		}
	}
	delete(c.entries, oldest)
}

func (e *hostEntry) usable(now time.Time) bool {
	return len(e.addresses) > 0 && now.Sub(e.answeredAt) <= staleLifetime
}

func (e *hostEntry) use(now time.Time) ([]netip.Addr, uint64, error) {
	if !e.usable(now) {
		return nil, 0, ErrUnavailable
	}
	turn := e.turn
	e.turn++
	e.usedAt = now
	return e.addresses, turn, nil
}

// cleanAddresses sorts the addresses, so that rotation does not depend on the
// order of an answer, and limits how many are kept.
func cleanAddresses(addresses []netip.Addr) []netip.Addr {
	cleaned := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		cleaned = append(cleaned, address.Unmap())
	}
	slices.SortFunc(cleaned, netip.Addr.Compare)
	cleaned = slices.Compact(cleaned)
	return slices.Clone(cleaned[:min(len(cleaned), maxAddressesPerHost)])
}
