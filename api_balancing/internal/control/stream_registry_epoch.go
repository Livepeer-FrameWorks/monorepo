package control

// MaxPublisherLeaseEpoch bounds the lease epochs a peer cell may advertise.
// Commodore mints them per stream from 1, one per publisher lease, so no real
// stream comes near it; an epoch past it is forged or corrupt. Without a bound,
// one forged maximal epoch outranks every later real one and locks the real
// owner out of its registry slot.
const MaxPublisherLeaseEpoch int64 = 1 << 40

// maxPublisherOrdinalStep bounds how far apart two views of one cell's
// publisher can be. Epochs and source revisions are per-stream counters that
// advance by one per lease or transition, so even a peer disconnected across a
// long outage moves them by far less; a larger gap means one view was not drawn
// from the counter at all.
const maxPublisherOrdinalStep int64 = 1 << 32

// ExceedsPublisherLeaseEpoch reports a lease epoch no real stream reaches.
func ExceedsPublisherLeaseEpoch(epoch int64) bool {
	return epoch > MaxPublisherLeaseEpoch
}

// implausiblyAhead reports that a is further past b than the counter behind
// both can have moved. b <= 0 means there is no prior value to measure from.
func implausiblyAhead(a, b int64) bool {
	return b > 0 && a > b && a-b > maxPublisherOrdinalStep
}

// Ownership epochs order different publishers. A cell-local revision orders
// transitions of one owner only; equal epochs must retain the same identity.
// When exactly one view is legacy (no epoch), only the revision orders them:
// see legacyAndFencedOwnership. An advertisement implausibly far ahead of the
// held view is refused; a held view implausibly far ahead of an advertisement
// is the forged one and yields, so a record poisoned before these bounds
// existed heals at the owner's next advertisement.
func acceptPublisherAdvertisement(current, incoming Location) bool {
	if ExceedsPublisherLeaseEpoch(incoming.SourceLeaseEpoch) {
		return false
	}
	if ExceedsPublisherLeaseEpoch(current.SourceLeaseEpoch) {
		return true
	}
	if implausiblyAhead(incoming.SourceLeaseEpoch, current.SourceLeaseEpoch) || implausiblyAhead(incoming.SourceRevision, current.SourceRevision) {
		return false
	}
	if implausiblyAhead(current.SourceLeaseEpoch, incoming.SourceLeaseEpoch) || implausiblyAhead(current.SourceRevision, incoming.SourceRevision) {
		return true
	}
	if current.SourceLeaseEpoch == 0 && incoming.SourceLeaseEpoch == 0 {
		return true
	}
	if legacyAndFencedOwnership(current, incoming) {
		return incoming.SourceRevision > current.SourceRevision
	}
	if incoming.SourceLeaseEpoch < current.SourceLeaseEpoch {
		return false
	}
	if incoming.SourceLeaseEpoch > current.SourceLeaseEpoch {
		return true
	}
	if incoming.SourceGeneration != current.SourceGeneration || incoming.OwnerNodeID != current.OwnerNodeID ||
		incoming.SourceRuntimeName != current.SourceRuntimeName || incoming.SourceClusterID != current.SourceClusterID {
		return false
	}
	if incoming.SourceRevision < current.SourceRevision {
		return false
	}
	return incoming.SourceRevision != current.SourceRevision || incoming.SourceActive == current.SourceActive
}

// legacyAndFencedOwnership reports whether exactly one of two views of one
// cell's Location carries an ownership epoch. A legacy owner is an outage
// admission (or a pre-fencing edge): the cell's database admitted it under the
// stream lock after the fenced owner ended, and both transitions drew their
// revision from that one per-stream counter. No epoch can order the two, so the
// revision does: the legacy owner replaces a fenced owner only with a later
// revision, and a delayed fenced write cannot resurrect an owner the legacy one
// replaced.
func legacyAndFencedOwnership(a, b Location) bool {
	return (a.SourceLeaseEpoch == 0) != (b.SourceLeaseEpoch == 0)
}
