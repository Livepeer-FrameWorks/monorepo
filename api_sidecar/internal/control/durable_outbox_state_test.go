package control

// forgetDurableOutboxMemory drops what a Helmsman restart drops: everything
// about the outbox that is not on disk.
func forgetDurableOutboxMemory() {
	durableOutboxMu.Lock()
	defer durableOutboxMu.Unlock()
	durableOutboxMemory = newDurableOutboxState("")
}
