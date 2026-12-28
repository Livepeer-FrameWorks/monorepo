package federation

// wireTestWriters gives every connected mock peer a mailbox (so enqueue has
// somewhere to put frames) and returns a flush that synchronously drains each
// mailbox into its capture stream. It stands in for the per-peer writer goroutine
// connectPeer starts in production, without test goroutines or timing — call it
// after the peers are set up and call the returned flush before asserting on the
// capture streams.
func (pm *PeerManager) wireTestWriters() func() {
	pm.mu.Lock()
	for _, ps := range pm.peers {
		if ps.connected && ps.stream != nil && ps.mailbox == nil {
			ps.mailbox = newPeerMailbox()
		}
	}
	pm.mu.Unlock()

	return func() {
		pm.mu.RLock()
		defer pm.mu.RUnlock()
		for _, ps := range pm.peers {
			drainPeerMailbox(ps)
		}
	}
}

func drainPeerMailbox(ps *peerState) {
	if ps.mailbox == nil || ps.stream == nil {
		return
	}
	for msg := ps.mailbox.take(); msg != nil; msg = ps.mailbox.take() {
		_ = ps.stream.Send(msg)
	}
}
