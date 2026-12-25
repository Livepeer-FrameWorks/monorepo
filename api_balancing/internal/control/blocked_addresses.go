package control

import (
	"context"
	"slices"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const blockedAddressesSendTimeout = 5 * time.Second

// StartBlockedAddressLoop keeps the blocked IP addresses of connected nodes
// equal to what list returns, until ctx ends. list returns false while the
// blocklist was never loaded, and then nothing is sent.
func StartBlockedAddressLoop(ctx context.Context, interval time.Duration, list func() ([]string, bool), logger logging.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if addresses, loaded := list(); loaded {
			syncBlockedAddresses(ctx, addresses, logger)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// syncBlockedAddresses sends each connection the list it does not have yet.
// Only nodes of platform clusters get the addresses. Anyone can run a node of
// their own cluster and would read there what the platform blocks, so such a
// node gets an empty list, and Foghorn checks its targets and sources before it
// starts them.
func syncBlockedAddresses(ctx context.Context, addresses []string, logger logging.Logger) {
	now := time.Now()
	for nodeID, c := range registeredConns() {
		var want []string
		if IsPlatformSharedCluster(c.clusterID) {
			want = addresses
		} else if !relayOfficial.Load().fresh(now) {
			// Not known now. The node keeps the list it has.
			continue
		}
		if sent := c.blockedAddresses.Load(); sent != nil && slices.Equal(*sent, want) {
			continue
		}
		err := sendOnConnBounded(ctx, nodeID, c, &ipcpb.ControlMessage{
			Payload: &ipcpb.ControlMessage_BlockedAddresses{BlockedAddresses: &ipcpb.BlockedAddresses{Addresses: want}},
			SentAt:  timestamppb.Now(),
		}, blockedAddressesSendTimeout)
		if err != nil {
			logger.WithError(err).WithField("node_id", nodeID).Warn("Node did not get the blocked addresses; trying again")
			continue
		}
		c.blockedAddresses.Store(&want)
	}
}
