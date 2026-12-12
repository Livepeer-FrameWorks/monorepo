package main

import (
	"context"
	"time"
)

func runCatalogRefreshes(ctx context.Context, interval time.Duration, refresh func() error) {
	const initialBackoff = 5 * time.Second
	const maximumBackoff = time.Minute
	backoff := initialBackoff
	for ctx.Err() == nil {
		started := time.Now()
		var delay time.Duration
		if err := refresh(); err != nil {
			delay = min(backoff, interval)
			backoff = min(2*backoff, maximumBackoff)
		} else {
			delay = time.Until(started.Add(interval))
			backoff = initialBackoff
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
