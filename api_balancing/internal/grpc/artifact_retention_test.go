package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// approxDaysFromNow asserts a resolved retention timestamp lands ~days*24h in
// the future, tolerating test-execution slack.
func approxDaysFromNow(t *testing.T, got time.Time, days int32) {
	t.Helper()
	want := time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour)
	if diff := got.Sub(want); diff > time.Minute || diff < -time.Minute {
		t.Fatalf("retention_until = %v, want ~%v (off by %v)", got, want, diff)
	}
}

// TestResolveArtifactInitialRetention_CommodoreTrusted covers the path where
// the upstream Commodore call already ran the full per-class retention cascade
// and handed Foghorn a concrete day count. Foghorn must trust it verbatim and
// NOT re-resolve against Purser: a positive count becomes that horizon, and a
// non-positive count (0 or negative) means "never auto-expire" → NULL
// retention_until (Valid=false). Getting the 0 case wrong would silently expire
// artifacts a tenant intended to keep forever.
func TestResolveArtifactInitialRetention_CommodoreTrusted(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()

	t.Run("positive commodore days sets that horizon", func(t *testing.T) {
		days := int32(45)
		// Purser is nil; the commodore-trusted branch must not touch it.
		got := resolveArtifactInitialRetention(ctx, nil, "tenant-1", &days, log)
		if !got.Valid {
			t.Fatal("positive commodore days must yield a valid retention_until")
		}
		approxDaysFromNow(t, got.Time, 45)
	})

	t.Run("zero commodore days means keep forever (NULL)", func(t *testing.T) {
		zero := int32(0)
		got := resolveArtifactInitialRetention(ctx, nil, "tenant-1", &zero, log)
		if got.Valid {
			t.Fatalf("zero commodore days must yield NULL retention_until, got %v", got.Time)
		}
	})

	t.Run("negative commodore days also means keep forever", func(t *testing.T) {
		neg := int32(-5)
		got := resolveArtifactInitialRetention(ctx, nil, "tenant-1", &neg, log)
		if got.Valid {
			t.Fatalf("negative commodore days must yield NULL retention_until, got %v", got.Time)
		}
	})
}
