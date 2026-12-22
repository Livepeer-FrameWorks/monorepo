package blocklist

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// Hit is how often one entry refused something since it was last taken.
type Hit struct {
	EntryID string
	Count   int64
	Last    time.Time
}

// HitCounter counts refusals per blocklist entry in memory, so a refusal
// writes nothing. It holds one element per entry that refused, so its size is
// bounded by the blocklist. The zero value is ready to use, and a nil counter
// counts nothing.
type HitCounter struct {
	mu   sync.Mutex
	hits map[string]Hit
}

// Add counts one refusal by entryID.
func (c *HitCounter) Add(entryID string, at time.Time) {
	if c == nil || entryID == "" {
		return
	}
	c.PutBack([]Hit{{EntryID: entryID, Count: 1, Last: at}})
}

// Take removes and returns up to limit entries in ID order.
func (c *HitCounter) Take(limit int) []Hit {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	batch := make([]Hit, 0, min(limit, len(c.hits)))
	for id, hit := range c.hits {
		if len(batch) == limit {
			break
		}
		batch = append(batch, hit)
		delete(c.hits, id)
	}
	slices.SortFunc(batch, func(a, b Hit) int { return strings.Compare(a.EntryID, b.EntryID) })
	return batch
}

// PutBack adds a batch that could not be reported to what was counted since.
func (c *HitCounter) PutBack(batch []Hit) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hits == nil {
		c.hits = make(map[string]Hit)
	}
	for _, hit := range batch {
		total := c.hits[hit.EntryID]
		total.EntryID = hit.EntryID
		total.Count += hit.Count
		if hit.Last.After(total.Last) {
			total.Last = hit.Last
		}
		c.hits[hit.EntryID] = total
	}
}
