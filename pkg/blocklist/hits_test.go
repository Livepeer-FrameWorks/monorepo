package blocklist

import (
	"fmt"
	"testing"
	"time"
)

func TestHitCounterAggregatesPerEntryAndKeepsAFailedBatch(t *testing.T) {
	var c HitCounter
	first, last := time.Unix(1_700_000_000, 0), time.Unix(1_700_000_060, 0)
	c.Add("a", last)
	c.Add("a", first)
	c.Add("b", first)
	c.Add("", first)

	batch := c.Take(10)
	if len(batch) != 2 || batch[0] != (Hit{EntryID: "a", Count: 2, Last: last}) || batch[1] != (Hit{EntryID: "b", Count: 1, Last: first}) {
		t.Fatalf("batch = %+v", batch)
	}
	if again := c.Take(10); len(again) != 0 {
		t.Fatalf("hits were taken twice: %+v", again)
	}
	c.Add("a", first)
	c.PutBack(batch)
	if merged := c.Take(10); len(merged) != 2 || merged[0] != (Hit{EntryID: "a", Count: 3, Last: last}) {
		t.Fatalf("after a failed report = %+v, want 3 hits of a", merged)
	}
}

func TestHitCounterBoundsTheBatch(t *testing.T) {
	var c HitCounter
	for i := range 25 {
		c.Add(fmt.Sprintf("entry-%02d", i), time.Unix(int64(i+1), 0))
	}
	total := 0
	for _, want := range []int{10, 10, 5, 0} {
		batch := c.Take(10)
		if len(batch) != want {
			t.Fatalf("batch of %d, want %d", len(batch), want)
		}
		total += len(batch)
	}
	if total != 25 {
		t.Fatalf("took %d entries, want 25", total)
	}
	var none *HitCounter
	none.Add("a", time.Now())
}
