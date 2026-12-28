// Package leases protects local cached artifacts from deletion while Mist is
// using them. Two lease kinds:
//
//   - SourceLease lives between STREAM_SOURCE (returns local path) and
//     STREAM_END. This is the primary disk protection. Mist re-reads the file
//     across viewers, seeks, and reconnects; the file must stay until the
//     stream itself is gone.
//   - ViewerLease lives between USER_NEW and USER_END. This is heat/accounting
//     only — viewer churn must not toggle disk protection because a single
//     stream serves many viewers without firing new STREAM_SOURCE events.
//
// A file is deletable only when both lease types are absent for it.
package leases

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/dvrprotect"
)

// ErrLeaseHeld is returned by destructive helpers when at least one lease
// still pins the target.
var ErrLeaseHeld = errors.New("lease held")

// ErrSegmentsHeld refuses the space-reclaim removal of a DVR directory that holds segment files the segment ledger
// does not hold (see package dvrprotect). It is an ErrLeaseHeld, so the cleanup skips the directory.
var ErrSegmentsHeld = fmt.Errorf("%w: DVR directory holds segment files the segment ledger does not hold", ErrLeaseHeld)

const sourceMissingDwell = 10 * time.Second

// AssetKey identifies a logical asset. For VOD the Hash is the Mist
// internal_name (the suffix of vod+), not the artifact hash — those are not
// the same value in Foghorn. For DVR the Hash is the dvr_artifact_id.
type AssetKey struct {
	Type string // "vod" | "dvr"
	Hash string
}

// SegmentIndex is the subset of control.LocalSegmentIndex this package needs.
// Decoupling via interface keeps the leases package free of an api_sidecar/internal/control import.
type SegmentIndex interface {
	AcquireView(dvrHash, segmentName string)
	ReleaseView(dvrHash, segmentName string)
}

// SourceLease — primary disk protection.
type SourceLease struct {
	StreamName   string
	LocalPaths   []string
	Key          AssetKey
	SegmentNames []string // dvr only
	Degraded     bool     // dvr with unrecoverable segment list; cleanup pauses while held
	Acquired     time.Time
	LastSeen     time.Time
	missingSince time.Time
}

// ViewerLease — heat / accounting.
type ViewerLease struct {
	SessionID    string
	StreamName   string
	LocalPath    string
	Acquired     time.Time
	LastSeen     time.Time
	missingPolls int // reconciliation 2-strikes
	refs         int // for idempotent re-acquire of same sessionID
}

// Tracker is the process-global lease tracker. Safe for concurrent use.
type Tracker struct {
	mu sync.RWMutex

	sources map[string]*SourceLease // streamName → lease
	viewers map[string]*ViewerLease // sessionID  → lease

	// Reverse indexes for fast lookups during cleanup paths.
	pathSource  map[string]map[string]struct{}   // localPath → set of streamNames
	pathViewer  map[string]map[string]struct{}   // localPath → set of sessionIDs
	assetSource map[AssetKey]map[string]struct{} // assetKey → set of streamNames

	// Segment-level refcount fan-out for DVR. Nil-safe: when nil, a resolved
	// DVR source lease still tracks the SegmentNames in the SourceLease but skips
	// view refcounting (useful in tests).
	segments SegmentIndex

	// Heat is bumped on viewer first-acquire.
	heat *HeatTracker

	// registry, when attached, is kept consistent with the source leases under
	// t.mu: ReconcileResolvedSource records and ReleaseSource forgets its entry
	// in the same critical section, so a lease and its registry entry cannot be
	// observed to disagree or be torn against a concurrent STREAM_END.
	registry *SourceRegistry

	// degradedDvrCount is the count of DVR source leases with Degraded=true.
	// When >0, DVR destructive cleanup must pause.
	degradedDvrCount int

	// degradedVodCount is the count of VOD source leases with Degraded=true.
	// Active streams whose stream-name internal_name does not resolve to an
	// artifact_hash on this node (e.g. boot rebuild without a Commodore
	// roundtrip) install a degraded lease with no LocalPaths. While >0,
	// operator VOD destructive cleanup pauses globally — the alternative
	// is letting cleanup delete a backing file whose hash this sidecar
	// cannot map back to the active stream name.
	degradedVodCount int
}

// NewTracker constructs a tracker. Pass a SegmentIndex implementation
// (typically control.LocalSegmentIndexInstance(...)) and the heat tracker.
func NewTracker(segments SegmentIndex, heat *HeatTracker) *Tracker {
	return &Tracker{
		sources:     make(map[string]*SourceLease),
		viewers:     make(map[string]*ViewerLease),
		pathSource:  make(map[string]map[string]struct{}),
		pathViewer:  make(map[string]map[string]struct{}),
		assetSource: make(map[AssetKey]map[string]struct{}),
		segments:    segments,
		heat:        heat,
	}
}

// AcquireResolvedSource is the authoritative STREAM_SOURCE writer. Unlike the
// poller's ReconcileResolvedSource (which preserves a resolved lease because the
// artifact scan is not authoritative), STREAM_SOURCE IS the authority for the
// path/key, so this method installs the resolution over any degraded or stale
// scanner-derived lease:
//   - no lease → install resolved,
//   - degraded or differing lease → replace in place (clears the degraded
//     posture and its counter, pins the real path/key),
//   - exact resolved match → refresh liveness only.
//
// The source-registry entry is recorded under the SAME lock, so a stream's lease
// and registry entry cannot be torn against a concurrent STREAM_END or reconcile.
func (t *Tracker) AcquireResolvedSource(streamName string, localPaths []string, key AssetKey, segmentNames []string, entry SourceEntry) {
	if t == nil || streamName == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.sources[streamName]; ok {
		if resolvedSourceMatches(existing, localPaths, key, segmentNames) {
			existing.LastSeen = time.Now()
			existing.missingSince = time.Time{}
		} else {
			t.replaceSourceResolutionLocked(existing, streamName, localPaths, key, segmentNames)
		}
	} else {
		t.installSourceLocked(streamName, localPaths, key, segmentNames, false)
	}
	t.recordRegistryLocked(streamName, entry)
}

// resolvedSourceMatches reports whether an existing lease is already the resolved
// state STREAM_SOURCE would install: not degraded, same asset key, same local
// paths and segment names (order-insensitive). Only then may the authoritative
// writer skip the replace and merely refresh liveness.
func resolvedSourceMatches(existing *SourceLease, localPaths []string, key AssetKey, segmentNames []string) bool {
	return !existing.Degraded &&
		existing.Key == key &&
		equalStringSet(existing.LocalPaths, localPaths) &&
		equalStringSet(existing.SegmentNames, segmentNames)
}

func equalStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		if seen[s] == 0 {
			return false
		}
		seen[s]--
	}
	return true
}

// installSourceLocked creates a fresh SourceLease and its index/refcount/counter
// bookkeeping. Caller holds t.mu and has verified no lease exists for streamName.
func (t *Tracker) installSourceLocked(streamName string, localPaths []string, key AssetKey, segmentNames []string, degraded bool) {
	lease := &SourceLease{
		StreamName:   streamName,
		LocalPaths:   append([]string(nil), localPaths...),
		Key:          key,
		SegmentNames: append([]string(nil), segmentNames...),
		Degraded:     degraded,
		Acquired:     time.Now(),
		LastSeen:     time.Now(),
	}
	t.sources[streamName] = lease
	for _, p := range lease.LocalPaths {
		t.addPathSource(p, streamName)
	}
	if key.Hash != "" || key.Type != "" {
		t.addAssetSource(key, streamName)
	}
	if key.Type == "dvr" && t.segments != nil {
		for _, seg := range lease.SegmentNames {
			t.segments.AcquireView(key.Hash, seg)
		}
	}
	if degraded {
		switch key.Type {
		case "dvr":
			t.degradedDvrCount++
		case "vod":
			t.degradedVodCount++
		}
	}
}

// replaceSourceResolutionLocked rewrites an existing lease in place to the
// resolved (non-degraded) data, keeping the map entry. Caller holds t.mu. It
// undoes the old resolution's index entries and segment refcounts (mirroring
// releaseSourceLocked), decrements the degraded counter iff the old lease was
// degraded, then installs the new resolution and clears Degraded — leaving
// pathSource, assetSource, the segment index and degradedDvrCount/degradedVodCount
// consistent whether the old lease was degraded or a stale resolved one.
func (t *Tracker) replaceSourceResolutionLocked(existing *SourceLease, streamName string, localPaths []string, key AssetKey, segmentNames []string) {
	for _, p := range existing.LocalPaths {
		t.removePathSource(p, streamName)
	}
	if existing.Key.Hash != "" || existing.Key.Type != "" {
		t.removeAssetSource(existing.Key, streamName)
	}
	if existing.Key.Type == "dvr" && t.segments != nil {
		for _, seg := range existing.SegmentNames {
			t.segments.ReleaseView(existing.Key.Hash, seg)
		}
	}
	if existing.Degraded {
		switch existing.Key.Type {
		case "dvr":
			if t.degradedDvrCount > 0 {
				t.degradedDvrCount--
			}
		case "vod":
			if t.degradedVodCount > 0 {
				t.degradedVodCount--
			}
		}
	}

	existing.LocalPaths = append([]string(nil), localPaths...)
	existing.Key = key
	existing.SegmentNames = append([]string(nil), segmentNames...)
	existing.Degraded = false
	existing.LastSeen = time.Now()
	existing.missingSince = time.Time{}

	for _, p := range existing.LocalPaths {
		t.addPathSource(p, streamName)
	}
	if key.Hash != "" || key.Type != "" {
		t.addAssetSource(key, streamName)
	}
	if key.Type == "dvr" && t.segments != nil {
		for _, seg := range existing.SegmentNames {
			t.segments.AcquireView(key.Hash, seg)
		}
	}
}

// SourceOutcome reports what a reconcile call did, so the poller can log only on
// real state transitions. The source registry is recorded internally, under the
// tracker lock, on create/upgrade — the poller must NOT record it separately.
type SourceOutcome int

const (
	SourceUnchanged SourceOutcome = iota // existing lease refreshed, nothing changed
	SourceCreated                        // a missing lease was created
	SourceUpgraded                       // a degraded lease was resolved
)

// ReconcileResolvedSource is the poller's reconciliation entry for an active
// stream the scanner could resolve. STREAM_SOURCE is authoritative for a
// resolved lease's path/key (independent of the artifact scan, which can be
// stale after an incomplete pass), so reconciliation must NEVER rewrite a
// resolved lease from scan data — doing so could unpin the live file. Under one
// lock it:
//   - creates a missing lease (returns SourceCreated),
//   - upgrades a degraded lease to resolved (SourceUpgraded),
//   - refreshes an existing resolved lease WITHOUT touching its path/key
//     (SourceUnchanged).
//
// On create/upgrade it records the supplied source-registry entry under the SAME
// lock, so the lease and the registry cannot disagree and cannot be torn against
// a concurrent STREAM_END (which removes both via ReleaseSource under this lock).
// Callers must NOT call SourceRegistry.Record separately.
func (t *Tracker) ReconcileResolvedSource(streamName string, localPaths []string, key AssetKey, segmentNames []string, entry SourceEntry) SourceOutcome {
	if t == nil || streamName == "" {
		return SourceUnchanged
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	existing, ok := t.sources[streamName]
	if !ok {
		t.installSourceLocked(streamName, localPaths, key, segmentNames, false)
		t.recordRegistryLocked(streamName, entry)
		return SourceCreated
	}
	if existing.Degraded {
		t.replaceSourceResolutionLocked(existing, streamName, localPaths, key, segmentNames)
		t.recordRegistryLocked(streamName, entry)
		return SourceUpgraded
	}
	// Resolved lease is authoritative — preserve path/key, refresh liveness only.
	existing.LastSeen = time.Now()
	existing.missingSince = time.Time{}
	return SourceUnchanged
}

// EnsureDegradedSource is the poller's entry for an active stream it could NOT
// resolve. It installs a type-only degraded lease when none exists (returns
// SourceCreated) so destructive cleanup pauses fail-closed, but never downgrades
// an existing resolved lease — an existing lease of either kind is only refreshed
// (SourceUnchanged). The outcome lets the caller warn only on the transition.
func (t *Tracker) EnsureDegradedSource(streamName string, key AssetKey) SourceOutcome {
	if t == nil || streamName == "" {
		return SourceUnchanged
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.sources[streamName]; ok {
		existing.LastSeen = time.Now()
		existing.missingSince = time.Time{}
		return SourceUnchanged
	}
	t.installSourceLocked(streamName, nil, key, nil, true)
	return SourceCreated
}

// recordRegistryLocked records a source-registry entry under the SAME streamName
// as the lease, while the caller holds t.mu — keeping the lease and registry
// mutations atomic AND under one key, so a caller cannot install a lease and a
// registry entry under different names. Lock ordering is always tracker.mu →
// registry.mu; nothing takes them in the reverse order.
func (t *Tracker) recordRegistryLocked(streamName string, entry SourceEntry) {
	if t.registry == nil || streamName == "" {
		return
	}
	entry.StreamName = streamName
	t.registry.Record(entry)
}

// AttachSourceRegistry couples a SourceRegistry to this tracker so lease and
// registry mutations for a stream happen in the same critical section. A nil
// registry is a no-op (it never detaches), so re-installing a tracker without a
// registry argument keeps its existing one.
func (t *Tracker) AttachSourceRegistry(r *SourceRegistry) {
	if t == nil || r == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.registry = r
}

// ReleaseSource removes a SourceLease, undoes its segment refcounts, and forgets
// the attached registry entry — all under one lock so a stream's lease and
// registry entry are removed atomically (STREAM_END counterpart to
// ReconcileResolvedSource). Idempotent for unknown streamName.
func (t *Tracker) ReleaseSource(streamName string) {
	if t == nil || streamName == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.releaseSourceLocked(streamName)
	if t.registry != nil {
		t.registry.Forget(streamName)
	}
}

func (t *Tracker) releaseSourceLocked(streamName string) {
	lease, ok := t.sources[streamName]
	if !ok {
		return
	}
	delete(t.sources, streamName)

	for _, p := range lease.LocalPaths {
		t.removePathSource(p, streamName)
	}
	if lease.Key.Hash != "" || lease.Key.Type != "" {
		t.removeAssetSource(lease.Key, streamName)
	}

	if lease.Key.Type == "dvr" && t.segments != nil {
		for _, seg := range lease.SegmentNames {
			t.segments.ReleaseView(lease.Key.Hash, seg)
		}
	}

	if lease.Degraded {
		switch lease.Key.Type {
		case "dvr":
			if t.degradedDvrCount > 0 {
				t.degradedDvrCount--
			}
		case "vod":
			if t.degradedVodCount > 0 {
				t.degradedVodCount--
			}
		}
	}
}

// AcquireViewer is idempotent for same sessionID: refreshes LastSeen, bumps
// the internal refcount, and does not double-bump heat. First-time acquires
// touch the heat tracker once.
func (t *Tracker) AcquireViewer(sessionID, streamName, localPath string) {
	if t == nil || sessionID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if existing, ok := t.viewers[sessionID]; ok {
		existing.LastSeen = time.Now()
		existing.missingPolls = 0
		existing.refs++
		return
	}

	lease := &ViewerLease{
		SessionID:  sessionID,
		StreamName: streamName,
		LocalPath:  localPath,
		Acquired:   time.Now(),
		LastSeen:   time.Now(),
		refs:       1,
	}
	t.viewers[sessionID] = lease
	if localPath != "" {
		t.addPathViewer(localPath, sessionID)
	}
	if t.heat != nil && localPath != "" {
		t.heat.Touch(localPath)
	}
}

// ReleaseViewer removes a ViewerLease. Idempotent for unknown sessionID.
func (t *Tracker) ReleaseViewer(sessionID string) {
	if t == nil || sessionID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.releaseViewerLocked(sessionID)
}

func (t *Tracker) releaseViewerLocked(sessionID string) {
	lease, ok := t.viewers[sessionID]
	if !ok {
		return
	}
	delete(t.viewers, sessionID)
	if lease.LocalPath != "" {
		t.removePathViewer(lease.LocalPath, sessionID)
	}
}

// DeletePathIfUnleased is the TOCTOU-safe deletion path for clip/VOD files.
// The lease check and the os.Remove run under the same lock, so a STREAM_SOURCE
// arriving between the check and the remove cannot interleave: the resolved-source
// writer will block until this function returns, then either install the lease for a
// still-present file (cleanup didn't fire) or against a gone path (cleanup
// succeeded — Mist's STREAM_SOURCE will then resolve elsewhere).
//
// Trade-off: the tracker mutex is held during a small synchronous unlink. For
// clip/VOD this is a single file system call. DVR directory removal uses
// DeleteDVRDirIfUnleased instead.
func (t *Tracker) DeletePathIfUnleased(absPath string) error {
	if t == nil {
		return os.Remove(absPath)
	}
	if absPath == "" {
		return errors.New("empty path")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.pathSource[absPath]; ok {
		return ErrLeaseHeld
	}
	if _, ok := t.pathViewer[absPath]; ok {
		return ErrLeaseHeld
	}
	return os.Remove(absPath)
}

// DeleteBlockCacheIfUnleased is the TOCTOU-safe removal of a relay block cache
// (<asset>.blocks). The lease check and one rename run under the tracker mutex,
// so a reader finds the whole cache or none; the recursive remove runs after it.
// What an interrupted remove leaves is a retired cache, which cache eviction
// reclaims.
func (t *Tracker) DeleteBlockCacheIfUnleased(cacheDir string) error {
	if t == nil {
		return os.RemoveAll(cacheDir)
	}
	retired, err := t.retireUnleasedBlockCache(cacheDir)
	if err != nil || retired == "" {
		return err
	}
	return os.RemoveAll(retired)
}

func (t *Tracker) retireUnleasedBlockCache(cacheDir string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.pathSource[cacheDir]; ok {
		return "", ErrLeaseHeld
	}
	if _, ok := t.pathViewer[cacheDir]; ok {
		return "", ErrLeaseHeld
	}
	return retireBlockCache(cacheDir)
}

// DeleteDVRDirIfUnleased is the TOCTOU-safe DVR directory removal for this
// node's own space reclaim. The lease check and one rename out of the dvr tree
// run under the tracker mutex; the recursive remove, which can take long on big
// trees, runs after it, so STREAM_SOURCE and USER_NEW never wait for it.
// ErrRetiredDVRRemains means the recording is gone from the dvr tree but not
// yet from disk. Refuses when degraded-cleanup is active (any DVR source lease
// without a resolved hash exists) so an unresolved chapter cannot lose its
// backing tree, and with ErrSegmentsHeld while the directory holds segment
// files the segment ledger does not hold.
func (t *Tracker) DeleteDVRDirIfUnleased(dvrDir, dvrHash string) error {
	if dvrDir == "" {
		return errors.New("empty dvr dir")
	}
	if dvrprotect.HoldsAny(dvrDir) {
		return ErrSegmentsHeld
	}
	return t.RemoveDVRDirIfUnleased(dvrDir, dvrHash)
}

// RemoveDVRDirIfUnleased removes a recording directory whose data is to be
// removed (a tenant's delete, retention end, account erasure): leases and the
// degraded-cleanup posture refuse it as in DeleteDVRDirIfUnleased, held segment
// files do not.
func (t *Tracker) RemoveDVRDirIfUnleased(dvrDir, dvrHash string) error {
	if dvrDir == "" {
		return errors.New("empty dvr dir")
	}
	if t == nil {
		return os.RemoveAll(dvrDir)
	}
	retired, err := t.retireUnleasedDVRDir(dvrDir, dvrHash)
	if err != nil {
		return err
	}
	return removeRetiredDVR(retired)
}

func (t *Tracker) retireUnleasedDVRDir(dvrDir, dvrHash string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.degradedDvrCount > 0 {
		return "", ErrLeaseHeld
	}
	for k := range t.assetSource {
		if k.Type == "dvr" && k.Hash == dvrHash {
			return "", ErrLeaseHeld
		}
	}
	return retireDVRDir(dvrDir)
}

// IsPathLeased returns true when at least one source or viewer lease pins path.
func (t *Tracker) IsPathLeased(path string) bool {
	if t == nil || path == "" {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if _, ok := t.pathSource[path]; ok {
		return true
	}
	if _, ok := t.pathViewer[path]; ok {
		return true
	}
	return false
}

// StreamsHoldingPaths returns, sorted, the Mist streams whose source lease or
// viewer sessions pin any of paths.
func (t *Tracker) StreamsHoldingPaths(paths []string) []string {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	streams := map[string]struct{}{}
	for _, path := range paths {
		for stream := range t.pathSource[path] {
			streams[stream] = struct{}{}
		}
		for session := range t.pathViewer[path] {
			if lease := t.viewers[session]; lease != nil && lease.StreamName != "" {
				streams[lease.StreamName] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(streams))
	for stream := range streams {
		names = append(names, stream)
	}
	sort.Strings(names)
	return names
}

// StreamsHoldingAsset returns the sorted names of the streams whose source
// lease names the asset, whatever local paths they hold.
func (t *Tracker) StreamsHoldingAsset(key AssetKey) []string {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	names := make([]string, 0, len(t.assetSource[key]))
	for stream := range t.assetSource[key] {
		names = append(names, stream)
	}
	sort.Strings(names)
	return names
}

// IsAssetLeased returns true when any source lease pins the asset key.
// Useful for DVR directory deletes that need to refuse if any chapter is
// currently held.
func (t *Tracker) IsAssetLeased(key AssetKey) bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	for k := range t.assetSource {
		if k.Type == key.Type && k.Hash == key.Hash {
			return true
		}
	}
	return false
}

// DegradedVodCleanupActive reports whether any VOD source lease is in
// degraded state (active stream whose internal_name does not map to a
// known artifact_hash on this node). Callers of operator VOD destructive
// cleanup refuse while this is true — without an internal_name→hash
// mapping the lease cannot pin the backing file path, so the only safe
// option is to block all VOD deletes globally until reconciliation clears
// the ambiguity.
func (t *Tracker) DegradedVodCleanupActive() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.degradedVodCount > 0
}

// DegradedDvrCleanupActive reports whether any DVR source lease is in degraded
// mode. Callers use this to pause DVR destructive cleanup.
func (t *Tracker) DegradedDvrCleanupActive() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.degradedDvrCount > 0
}

// ReconcileSources releases SourceLeases only after a full source-missing dwell.
// Callers MUST only invoke after a successful GetActiveStreams call; on poll
// error they must not call this function.
func (t *Tracker) ReconcileSources(present map[string]struct{}) []string {
	return t.ReconcileSourcesAt(present, time.Now())
}

// ReconcileSourcesAt is ReconcileSources with an explicit authoritative
// observation time. The elapsed-time dwell keeps accelerator sweeps from
// shortening the protection window that was originally provided by two
// ten-second lifecycle polls.
func (t *Tracker) ReconcileSourcesAt(present map[string]struct{}, observedAt time.Time) []string {
	if t == nil {
		return nil
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var released []string
	for name, lease := range t.sources {
		if _, ok := present[name]; ok {
			lease.missingSince = time.Time{}
			lease.LastSeen = observedAt
			continue
		}
		if lease.missingSince.IsZero() {
			lease.missingSince = observedAt
			continue
		}
		if !observedAt.Before(lease.missingSince.Add(sourceMissingDwell)) {
			released = append(released, name)
		}
	}
	for _, name := range released {
		t.releaseSourceLocked(name)
		// Forget the registry entry under the SAME lock as the lease removal.
		// A separate post-reconcile forget by the poller could race a concurrent
		// STREAM_SOURCE that reinstalled the lease+entry, deleting the fresh entry.
		if t.registry != nil {
			t.registry.Forget(name)
		}
	}
	return released
}

// LookupSource returns the source-registry entry for streamName under the
// tracker lock, so a reader observes registry state through the same
// synchronization boundary that mutates the lease and the entry together
// (recordRegistryLocked / ReleaseSource / ReconcileSources). Returns false when
// unregistered or when no registry is attached.
func (t *Tracker) LookupSource(streamName string) (SourceEntry, bool) {
	if t == nil || streamName == "" {
		return SourceEntry{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.registry == nil {
		return SourceEntry{}, false
	}
	return t.registry.Lookup(streamName)
}

// ReconcileViewers does the same for ViewerLeases against active-clients.
func (t *Tracker) ReconcileViewers(present map[string]struct{}) []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var released []string
	for id, lease := range t.viewers {
		if _, ok := present[id]; ok {
			lease.missingPolls = 0
			lease.LastSeen = time.Now()
			continue
		}
		lease.missingPolls++
		if lease.missingPolls >= 2 {
			released = append(released, id)
		}
	}
	for _, id := range released {
		t.releaseViewerLocked(id)
	}
	return released
}

// SourceCount returns the current number of active source leases. For metrics.
func (t *Tracker) SourceCount() int {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.sources)
}

// ViewerCount returns the current number of active viewer leases. For metrics.
func (t *Tracker) ViewerCount() int {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.viewers)
}

// Reverse-index helpers (must be called with t.mu held).

func (t *Tracker) addPathSource(path, streamName string) {
	set, ok := t.pathSource[path]
	if !ok {
		set = make(map[string]struct{})
		t.pathSource[path] = set
	}
	set[streamName] = struct{}{}
}

func (t *Tracker) removePathSource(path, streamName string) {
	set, ok := t.pathSource[path]
	if !ok {
		return
	}
	delete(set, streamName)
	if len(set) == 0 {
		delete(t.pathSource, path)
	}
}

func (t *Tracker) addPathViewer(path, sessionID string) {
	set, ok := t.pathViewer[path]
	if !ok {
		set = make(map[string]struct{})
		t.pathViewer[path] = set
	}
	set[sessionID] = struct{}{}
}

func (t *Tracker) removePathViewer(path, sessionID string) {
	set, ok := t.pathViewer[path]
	if !ok {
		return
	}
	delete(set, sessionID)
	if len(set) == 0 {
		delete(t.pathViewer, path)
	}
}

func (t *Tracker) addAssetSource(key AssetKey, streamName string) {
	set, ok := t.assetSource[key]
	if !ok {
		set = make(map[string]struct{})
		t.assetSource[key] = set
	}
	set[streamName] = struct{}{}
}

func (t *Tracker) removeAssetSource(key AssetKey, streamName string) {
	set, ok := t.assetSource[key]
	if !ok {
		return
	}
	delete(set, streamName)
	if len(set) == 0 {
		delete(t.assetSource, key)
	}
}
