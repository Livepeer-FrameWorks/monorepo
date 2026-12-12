package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestCatalogRefreshRetriesFailuresBeforeTheNormalInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const interval = 15 * time.Minute
		start := time.Now()
		var attempts []time.Duration
		go runCatalogRefreshes(ctx, interval, func() error {
			attempts = append(attempts, time.Since(start))
			if len(attempts) <= 2 {
				return errors.New("RPC request rate limited")
			}
			return nil
		})
		time.Sleep(interval + 16*time.Second)
		cancel()
		synctest.Wait()
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, interval + 15*time.Second}
		if !slices.Equal(attempts, want) {
			t.Fatalf("catalog refresh times = %v, want %v", attempts, want)
		}
	})
}
