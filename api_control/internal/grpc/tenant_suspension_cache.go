package grpc

import (
	"context"
	"sync"
	"time"
)

// tenantSuspensionCacheTTL bounds how long a replica answers a delegated call
// from a suspension state it read itself. Suspension and its end clear the
// entry on the replica that ran them, and InvalidateTenantCache clears it on
// the replica Purser reaches; other replicas see the change within this bound.
const tenantSuspensionCacheTTL = 10 * time.Second

// tenantSuspensionCache holds each tenant's suspension state as last read from
// the database. The zero value is ready to use. Only a successful read is
// stored, so a lookup that cannot read the database still refuses the call.
type tenantSuspensionCache struct {
	mu      sync.Mutex
	entries map[string]tenantSuspensionEntry
	// generation advances on every invalidation. A read that began before an
	// invalidation does not store its answer, which may predate the change.
	generation uint64
	now        func() time.Time
}

type tenantSuspensionEntry struct {
	suspended bool
	expires   time.Time
}

func (c *tenantSuspensionCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// lookup returns the cached state and whether it is still fresh, plus the
// generation a caller passes to store after reading the database.
func (c *tenantSuspensionCache) lookup(tenantID string) (suspended, fresh bool, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[tenantID]
	if ok && c.clock().Before(entry.expires) {
		return entry.suspended, true, c.generation
	}
	return false, false, c.generation
}

// currentGeneration is the generation to pass to store for a read that starts
// now and does not consult the cache first.
func (c *tenantSuspensionCache) currentGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// store records a state read at generation, unless an invalidation happened
// since.
func (c *tenantSuspensionCache) store(tenantID string, suspended bool, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]tenantSuspensionEntry)
	}
	c.entries[tenantID] = tenantSuspensionEntry{suspended: suspended, expires: c.clock().Add(tenantSuspensionCacheTTL)}
}

// invalidate drops the tenant's entry and fences reads already in flight.
func (c *tenantSuspensionCache) invalidate(tenantID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	delete(c.entries, tenantID)
}

// tenantSuspended reports the tenant's suspension, reading the database when
// this replica holds no fresh answer. A failed read returns its error.
func (c *tenantSuspensionCache) tenantSuspended(ctx context.Context, tenantID string, read func(context.Context, string) (bool, error)) (bool, error) {
	suspended, fresh, generation := c.lookup(tenantID)
	if fresh {
		return suspended, nil
	}
	suspended, err := read(ctx, tenantID)
	if err != nil {
		return false, err
	}
	c.store(tenantID, suspended, generation)
	return suspended, nil
}
