package control

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

// EdgeTelemetryRefreshInterval is how often each replica looks for connected
// nodes whose telemetry token needs a successor.
const EdgeTelemetryRefreshInterval = 30 * time.Minute

var errNoTelemetrySeed = errors.New("node has no durable telemetry configuration")

// telemetryExpiryUnix returns when the seed's telemetry token expires, or 0
// when it carries none.
func telemetryExpiryUnix(seed *ipcpb.ConfigSeed) int64 {
	expiry, err := time.Parse(time.RFC3339, seed.GetTelemetry().GetExpiresAt())
	if err != nil || !seed.GetTelemetry().GetEnabled() {
		return 0
	}
	return expiry.Unix()
}

// edgeTelemetryTokenDue reports whether a token with this expiry is replaced
// now: in the second half of its life, or when it lives longer than any token
// issued today, as one preserved from an older durable seed may.
func edgeTelemetryTokenDue(expiresAt int64, now time.Time) bool {
	return expiresAt < now.Add(edgeTelemetryTokenTTL/2).Unix() || expiresAt > now.Add(edgeTelemetryTokenTTL+time.Minute).Unix()
}

// RefreshLocalEdgeTelemetryTokens sends every node connected to this replica
// its next telemetry token before the current one expires. vmauth judges a
// token by its signature and expiry alone, so a node that was evicted,
// retired or suspended stops writing metrics because its control connection
// has ended and nothing renews its token.
//
// The token travels in a full ConfigSeed, which every deployed Helmsman
// applies to the token file vmagent re-reads. Only the token of the node's
// durable seed changes, so the refresh needs no Quartermaster call. An
// expired token loses no samples: vmagent keeps them on disk and retries.
func RefreshLocalEdgeTelemetryTokens(logger logging.Logger) int {
	if registry == nil {
		return 0
	}
	sent := 0
	for nodeID, c := range registeredConns() {
		if c == nil || strings.TrimSpace(c.clusterID) == "" || !edgeTelemetryTokenDue(c.telemetryExpiresAt.Load(), time.Now()) {
			continue
		}
		refreshed, err := refreshEdgeTelemetryToken(nodeID, c.clusterID, c.ownerTenantID)
		if err != nil {
			logger.WithError(err).WithField("node_id", nodeID).Warn("Could not refresh the node's telemetry token; the next check repeats it")
		}
		if refreshed {
			sent++
		}
	}
	return sent
}

// StartEdgeTelemetryRefreshLoop runs RefreshLocalEdgeTelemetryTokens on every
// interval until ctx ends.
func StartEdgeTelemetryRefreshLoop(ctx context.Context, interval time.Duration, logger logging.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if refreshed := RefreshLocalEdgeTelemetryTokens(logger); refreshed > 0 {
				logger.WithField("nodes", refreshed).Info("Refreshed edge telemetry tokens")
			}
		}
	}
}

// refreshEdgeTelemetryToken reports false without an error for a node whose
// durable seed has no telemetry.
func refreshEdgeTelemetryToken(nodeID, clusterID, tenantID string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seed, err := prepareAndPersistConfigSeed(ctx, nodeID, func(latest *ipcpb.ConfigSeed) (*ipcpb.ConfigSeed, error) {
		if !latest.GetTelemetry().GetEnabled() {
			return nil, errNoTelemetrySeed
		}
		token, expiresAt, err := mintEdgeTelemetryToken(nodeID, clusterID, tenantID)
		if err != nil {
			return nil, err
		}
		next := proto.CloneOf(latest)
		next.Telemetry.BearerToken = token
		next.Telemetry.ExpiresAt = expiresAt.Format(time.RFC3339)
		return next, nil
	})
	if errors.Is(err, errNoTelemetrySeed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := SendLocalConfigSeed(nodeID, seed); err != nil {
		return false, err
	}
	return true, nil
}
