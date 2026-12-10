package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/identity"
)

// ArtifactKind classifies an artifact's lifecycle phase / playback surface.
type ArtifactKind int

const (
	// ArtifactKindVOD is a finalized VOD asset (uploaded file, finished clip,
	// or finalized DVR chapter). Runtime name vod+<internal_name>.
	ArtifactKindVOD ArtifactKind = iota + 1
	// ArtifactKindDVR is the rolling-DVR playback surface for an
	// actively-recording stream. Runtime name dvr+<internal_name>.
	ArtifactKindDVR
	// ArtifactKindClip is a clip artifact. Until it's finalized as a VOD
	// row, the routing path is the source pull; after finalize it routes
	// as vod+<internal_name>. Foghorn currently uses artifact_type='clip'
	// in foghorn.artifacts for in-flight + finalized clip artifacts; the
	// VOD-style runtime name applies once internal_name is set and the
	// row is ready.
	ArtifactKindClip
	// ArtifactKindProcessing is an in-flight processing job. Runtime name
	// processing+<artifact_hash>. Becomes ArtifactKindVOD (or DVR/Clip)
	// after the finalize hook fires.
	ArtifactKindProcessing
)

func (k ArtifactKind) String() string {
	switch k {
	case ArtifactKindVOD:
		return "vod"
	case ArtifactKindDVR:
		return "dvr"
	case ArtifactKindClip:
		return "clip"
	case ArtifactKindProcessing:
		return "processing"
	default:
		return "invalid"
	}
}

// ArtifactEntry is the registry's canonical view of an artifact (VOD, DVR,
// Clip, or in-flight Processing job).
type ArtifactEntry struct {
	Kind            ArtifactKind
	ArtifactHash    string
	InternalName    string // artifact internal_name; empty for processing-only jobs
	StreamID        string // parent source stream
	StreamInternal  string // parent source internal_name
	TenantID        string
	Status          string
	Format          string
	RuntimeName     string // vod+/dvr+/processing+ with appropriate token
	OriginClusterID string
	StorageCluster  string
	HasThumbnails   bool
	HydratedAt      time.Time
	// HydrationSrc is one of "sql_artifact", "sql_processing_job",
	// "federation_ad", or "callback_finalize". Used by diagnostics.
	HydrationSrc string
}

// ErrUnknownArtifact mirrors ErrUnknownStream for artifact lookups.
var ErrUnknownArtifact = errors.New("stream_registry: unknown artifact")

// artifactDB is the minimal SQL surface the registry needs. Kept as an
// interface so tests can substitute an in-memory fake.
type artifactDB = foghorndb.DBTX

// artifactStore holds cached artifact entries alongside the source-stream
// cache on StreamRegistry. Kept as a sibling map so source/artifact lookups
// don't collide on keys (artifact_hash and stream_id share the UUID
// namespace).
type artifactStore struct {
	mu              sync.RWMutex
	byHash          map[string]*cachedArtifact // artifact_hash
	byInternal      map[string]*cachedArtifact // artifact internal_name (vod/dvr/clip)
	byProcessingKey map[string]*cachedArtifact // processing+<hash> → entry while in-flight

	// finalizeHooks fire whenever a processing job transitions to a
	// finalized artifact, allowing the registry to evict its processing
	// entry and re-hydrate the artifact row.
	finalizeHooks []func(artifactHash string)
}

type cachedArtifact struct {
	entry  ArtifactEntry
	cached time.Time
}

func newArtifactStore() *artifactStore {
	return &artifactStore{
		byHash:          make(map[string]*cachedArtifact),
		byInternal:      make(map[string]*cachedArtifact),
		byProcessingKey: make(map[string]*cachedArtifact),
	}
}

// ResolveArtifactByHash returns the ArtifactEntry for a given artifact
// hash, consulting the cache first, then SQL. The hash bridges processing
// and finalized artifacts — a job in flight has a foghorn.processing_jobs
// row keyed on this hash; once finalize fires, foghorn.artifacts carries
// the same hash. Both are checked.
func (r *StreamRegistry) ResolveArtifactByHash(ctx context.Context, db artifactDB, artifactHash string) (ArtifactEntry, error) {
	artifactHash = strings.TrimSpace(artifactHash)
	if artifactHash == "" {
		return ArtifactEntry{}, ErrUnknownArtifact
	}
	entry, fresh, stale := r.lookupArtifactEntry(r.artifacts.byHash, artifactHash)
	if fresh {
		r.observeResolve("artifact", "cache_hit", artifactHash)
		return entry, nil
	}
	if db == nil {
		// No SQL wired (registry-only cell): an expired entry is still the
		// best available answer; with nothing cached this stays a miss.
		if stale {
			r.observeResolve("artifact", "stale_served", artifactHash)
			return entry, nil
		}
		r.recordMiss(ctx, "artifact_hash", artifactHash)
		r.observeResolve("artifact", "unavailable", artifactHash)
		return ArtifactEntry{}, ErrUnknownArtifact
	}
	hydrated, err := r.hydrateArtifactFromSQL(ctx, db, "hash", artifactHash)
	if err == nil {
		r.observeResolve("artifact", "hydrated", artifactHash)
		return hydrated, nil
	}
	if errors.Is(err, ErrUnknownArtifact) {
		// Authoritative no-row: never serve stale over it.
		r.recordMiss(ctx, "artifact_hash", artifactHash)
		r.observeResolve("artifact", "miss", artifactHash)
		return ArtifactEntry{}, err
	}
	if stale {
		r.observeResolve("artifact", "stale_served", artifactHash)
		return entry, nil
	}
	r.observeResolve("artifact", "error", artifactHash)
	return ArtifactEntry{}, err
}

// ArtifactIdentityLayer is the identity facade's registry layer for artifacts: ResolveArtifactByHash over db,
// with ErrUnknownArtifact reported as the facade's authoritative not-found.
func (r *StreamRegistry) ArtifactIdentityLayer(db artifactDB) func(context.Context, string) (identity.ArtifactIdentity, error) {
	return func(ctx context.Context, artifactHash string) (identity.ArtifactIdentity, error) {
		entry, err := r.ResolveArtifactByHash(ctx, db, artifactHash)
		if err != nil {
			if errors.Is(err, ErrUnknownArtifact) {
				return identity.ArtifactIdentity{}, identity.ErrNotFound
			}
			return identity.ArtifactIdentity{}, err
		}
		return identity.ArtifactIdentity{
			ArtifactHash:       entry.ArtifactHash,
			Kind:               entry.Kind.String(),
			InternalName:       entry.InternalName,
			StreamInternalName: entry.StreamInternal,
			StreamID:           entry.StreamID,
			TenantID:           entry.TenantID,
			OriginClusterID:    entry.OriginClusterID,
			StorageClusterID:   entry.StorageCluster,
		}, nil
	}
}

// ResolveArtifactByInternalName resolves vod+/dvr+/clip artifacts by their
// artifact internal_name (the token after the prefix in vod+<internal>).
func (r *StreamRegistry) ResolveArtifactByInternalName(ctx context.Context, db artifactDB, internalName string) (ArtifactEntry, error) {
	internalName = strings.TrimSpace(internalName)
	if internalName == "" {
		return ArtifactEntry{}, ErrUnknownArtifact
	}
	entry, fresh, stale := r.lookupArtifactEntry(r.artifacts.byInternal, internalName)
	if fresh {
		r.observeResolve("artifact", "cache_hit", internalName)
		return entry, nil
	}
	if db == nil {
		if stale {
			r.observeResolve("artifact", "stale_served", internalName)
			return entry, nil
		}
		r.recordMiss(ctx, "artifact_internal_name", internalName)
		r.observeResolve("artifact", "unavailable", internalName)
		return ArtifactEntry{}, ErrUnknownArtifact
	}
	hydrated, err := r.hydrateArtifactFromSQL(ctx, db, "internal", internalName)
	if err == nil {
		r.observeResolve("artifact", "hydrated", internalName)
		return hydrated, nil
	}
	if errors.Is(err, ErrUnknownArtifact) {
		r.recordMiss(ctx, "artifact_internal_name", internalName)
		r.observeResolve("artifact", "miss", internalName)
		return ArtifactEntry{}, err
	}
	if stale {
		r.observeResolve("artifact", "stale_served", internalName)
		return entry, nil
	}
	r.observeResolve("artifact", "error", internalName)
	return ArtifactEntry{}, err
}

// ResolveByProcessingHash bridges the processing→artifact identity
// transition. A processing+<hash> Mist runtime name refers to either an
// in-flight processing_jobs row (Kind=Processing) or, if the job has
// already finalized, the resulting foghorn.artifacts row of the matching
// hash (Kind=VOD/DVR/Clip).
func (r *StreamRegistry) ResolveByProcessingHash(ctx context.Context, db artifactDB, artifactHash string) (ArtifactEntry, error) {
	artifactHash = strings.TrimSpace(artifactHash)
	if artifactHash == "" {
		return ArtifactEntry{}, ErrUnknownArtifact
	}
	// Finalized artifact wins over in-flight processing job — once the
	// VOD/DVR row exists, that's the authoritative entry. ResolveByHash
	// already prefers artifacts.
	hashEntry, hashFresh, hashStale := r.lookupArtifactEntry(r.artifacts.byHash, artifactHash)
	if hashFresh && hashEntry.Kind != ArtifactKindProcessing {
		r.observeResolve("artifact", "cache_hit", artifactHash)
		return hashEntry, nil
	}
	procEntry, procFresh, procStale := r.lookupArtifactEntry(r.artifacts.byProcessingKey, artifactHash)
	if procFresh {
		r.observeResolve("artifact", "cache_hit", artifactHash)
		return procEntry, nil
	}
	// Stale fallback mirrors the fresh priority: finalized hash entry first,
	// then in-flight processing entry.
	staleEntry, haveStale := ArtifactEntry{}, false
	if hashStale && hashEntry.Kind != ArtifactKindProcessing {
		staleEntry, haveStale = hashEntry, true
	} else if procStale {
		staleEntry, haveStale = procEntry, true
	}
	if db == nil {
		if haveStale {
			r.observeResolve("artifact", "stale_served", artifactHash)
			return staleEntry, nil
		}
		r.recordMiss(ctx, "processing_hash", artifactHash)
		r.observeResolve("artifact", "unavailable", artifactHash)
		return ArtifactEntry{}, ErrUnknownArtifact
	}
	// Prefer artifacts row (finalized). If absent, fall back to job row.
	if entry, err := r.hydrateArtifactFromSQL(ctx, db, "hash", artifactHash); err == nil {
		r.observeResolve("artifact", "hydrated", artifactHash)
		return entry, nil
	} else if !errors.Is(err, ErrUnknownArtifact) {
		if haveStale {
			r.observeResolve("artifact", "stale_served", artifactHash)
			return staleEntry, nil
		}
		r.observeResolve("artifact", "error", artifactHash)
		return ArtifactEntry{}, err
	}
	entry, err := r.hydrateProcessingFromSQL(ctx, db, artifactHash)
	if err == nil {
		r.observeResolve("artifact", "hydrated", artifactHash)
		return entry, nil
	}
	if errors.Is(err, ErrUnknownArtifact) {
		r.recordMiss(ctx, "processing_hash", artifactHash)
		r.observeResolve("artifact", "miss", artifactHash)
		return ArtifactEntry{}, err
	}
	if haveStale {
		r.observeResolve("artifact", "stale_served", artifactHash)
		return staleEntry, nil
	}
	r.observeResolve("artifact", "error", artifactHash)
	return ArtifactEntry{}, err
}

// OnProcessingFinalize is invoked from the existing finalize-hook code path
// when a processing job transitions to a finalized artifact. It evicts any
// cached processing entry so the next lookup re-hydrates against
// foghorn.artifacts. Finalize hooks registered via RegisterFinalizeHook
// fire as well so downstream consumers (Decklog, Chandler invalidation)
// can react.
func (r *StreamRegistry) OnProcessingFinalize(artifactHash string) {
	r.artifacts.mu.Lock()
	delete(r.artifacts.byProcessingKey, artifactHash)
	delete(r.artifacts.byHash, artifactHash)
	hooks := slices.Clone(r.artifacts.finalizeHooks)
	r.artifacts.mu.Unlock()
	r.publishDeleteArtifact(artifactHash)
	for _, h := range hooks {
		h(artifactHash)
	}
}

// RegisterFinalizeHook adds a callback fired after OnProcessingFinalize
// evicts the cache. Use for cross-system invalidation (Chandler etc.).
func (r *StreamRegistry) RegisterFinalizeHook(fn func(artifactHash string)) {
	r.artifacts.mu.Lock()
	defer r.artifacts.mu.Unlock()
	r.artifacts.finalizeHooks = append(r.artifacts.finalizeHooks, fn)
}

// UpsertLocalSource ensures the registry has an entry for a locally-
// owned source stream, hydrated with identity fields the caller already
// resolved (typically from a Commodore PUSH_REWRITE or ResolveIdentifier
// response). Avoids a redundant ResolveStreamContext round-trip when the
// caller already has the data. Safe to call repeatedly — merges into an
// existing entry's local Location rather than overwriting peer Locations.
//
// IngestMode/RuntimeName are derived from the entry's IngestMode field;
// callers that don't know the ingest mode can pass zero — RuntimeName
// will be empty and routing decisions will fall through to other sources.
func (r *StreamRegistry) UpsertLocalSource(entry StreamEntry) {
	if entry.InternalName == "" {
		return
	}
	if entry.OriginClusterID == "" {
		entry.OriginClusterID = r.clusterID
	}
	if entry.IngestMode != 0 && entry.RuntimeName == "" {
		entry.RuntimeName = RuntimeNameFor(entry.IngestMode, entry.InternalName)
	}
	if entry.HydratedAt.IsZero() {
		entry.HydratedAt = time.Now()
	}

	var snapshot StreamEntry
	r.mu.Lock()
	ce, ok := r.byInt[entry.InternalName]
	if !ok {
		if entry.Locations == nil {
			entry.Locations = make(map[string]Location)
		}
		ce = &cachedEntry{entry: entry, cached: time.Now()}
		r.byInt[entry.InternalName] = ce
		if entry.StreamID != "" {
			r.byID[entry.StreamID] = ce
		}
		if entry.PlaybackID != "" {
			r.byPlay[entry.PlaybackID] = ce
		}
		snapshot = ce.entry
		// The publish marshals outside the lock; sharing the live Locations map
		// with the next advertisement's write is a fatal map iteration/write race.
		snapshot.Locations = cloneLocations(ce.entry.Locations)
	} else {
		// Merge identity. Caller's data wins when previous fields are
		// empty so a fresh PUSH_REWRITE can fill PlaybackID a prior
		// internal-name-only resolution missed. Only identity is published:
		// the cached Locations may be stale for their writers, and publishing
		// them would roll back or erase newer ones.
		if entry.StreamID != "" && ce.entry.StreamID == "" {
			ce.entry.StreamID = entry.StreamID
			r.byID[entry.StreamID] = ce
		}
		if entry.TenantID != "" {
			ce.entry.TenantID = entry.TenantID
		}
		if entry.PlaybackID != "" && ce.entry.PlaybackID == "" {
			ce.entry.PlaybackID = entry.PlaybackID
			r.byPlay[entry.PlaybackID] = ce
		}
		if entry.IngestMode != 0 {
			ce.entry.IngestMode = entry.IngestMode
			ce.entry.RuntimeName = entry.RuntimeName
		}
		if entry.OriginClusterID != "" {
			ce.entry.OriginClusterID = entry.OriginClusterID
		}
		ce.cached = time.Now()
		snapshot = ce.entry
		snapshot.Locations = nil
	}
	r.mu.Unlock()
	r.publishUpsertSource(snapshot)
}

// UpsertFederatedSource records or updates a peer-owned source stream
// advertised via StreamAdvertisement. peerClusterID identifies the peer;
// entry carries identity fields (TenantID, PlaybackID, InternalName); and
// location carries per-cluster details (IsLiveNow, EdgeCandidates,
// AdTimestamp). The registry merges into Locations[peerClusterID] so
// multiple peers can advertise the same stream concurrently without
// overwriting each other.
//
// Called from federation/server.go handleStreamAdvertisement on every ad.
func (r *StreamRegistry) UpsertFederatedSource(peerClusterID string, entry StreamEntry, location Location) {
	if peerClusterID == "" || entry.InternalName == "" {
		return
	}
	if location.SourceLeaseEpoch < 0 {
		return
	}
	// Legacy withdrawals have no ownership epoch. Once a peer published a
	// fenced owner, an unversioned frame cannot erase it; and a legacy owner
	// (an outage admission) is ordered by its revision, so a withdrawal older
	// than the owner it would erase — a replayed or reordered frame — is stale.
	if !location.IsLiveNow && location.SourceLeaseEpoch == 0 {
		r.mu.RLock()
		ce := r.byInt[entry.InternalName]
		var held Location
		if ce != nil {
			held = ce.entry.Locations[peerClusterID]
		}
		r.mu.RUnlock()
		fenced := held.SourceLeaseEpoch > 0
		stale := held.SourceRevision > 0 && location.SourceRevision < held.SourceRevision
		if !fenced && !stale {
			r.withdrawFederatedSource(peerClusterID, entry.InternalName)
		}
		return
	}
	// The caller's key is the advertising cell, not a media cluster. It is
	// stored on the location so the record knows which cell it came from; the
	// field name predates the split and the debug view still labels it
	// cluster_id. A missing OriginClusterID is left missing: it names a media
	// cluster, and substituting a cell would assert an origin the sender never
	// claimed.
	location.ClusterID = peerClusterID
	// Relay termination is decided per edge, on EdgeCandidate.IsOrigin, which the
	// advertising cell sets from the node that actually holds the input. A
	// location-level origin flag cannot be derived here: OriginClusterID is a
	// media cluster and peerClusterID is the advertising cell, so comparing them
	// answers a different question than the one the name implies.
	location.UpdatedAt = time.Now()

	var identity StreamEntry
	r.mu.Lock()
	ce, ok := r.byInt[entry.InternalName]
	if ok {
		if ce.entry.TenantID != "" && ce.entry.TenantID != entry.TenantID {
			r.mu.Unlock()
			return
		}
		if !acceptPublisherAdvertisement(ce.entry.Locations[peerClusterID], location) {
			r.mu.Unlock()
			return
		}
	}
	if !ok {
		if entry.HydratedAt.IsZero() {
			entry.HydratedAt = time.Now()
		}
		if entry.Locations == nil {
			entry.Locations = make(map[string]Location)
		}
		entry.Locations[peerClusterID] = location
		ce = &cachedEntry{entry: entry, cached: time.Now()}
		r.byInt[entry.InternalName] = ce
		if entry.StreamID != "" {
			r.byID[entry.StreamID] = ce
		}
		if entry.PlaybackID != "" {
			r.byPlay[entry.PlaybackID] = ce
		}
		identity = ce.entry
	} else {
		if entry.PlaybackID != "" && ce.entry.PlaybackID == "" {
			ce.entry.PlaybackID = entry.PlaybackID
			r.byPlay[entry.PlaybackID] = ce
		}
		if entry.TenantID != "" && ce.entry.TenantID == "" {
			ce.entry.TenantID = entry.TenantID
		}
		if ce.entry.OriginClusterID == "" {
			ce.entry.OriginClusterID = entry.OriginClusterID
		}
		if ce.entry.Locations == nil {
			ce.entry.Locations = make(map[string]Location)
		}
		ce.entry.Locations[peerClusterID] = location
		ce.cached = time.Now()
		identity = ce.entry
	}
	identity.Locations = map[string]Location{peerClusterID: location}
	r.mu.Unlock()
	r.publishUpsertSource(identity)
}

// withdrawFederatedSource removes a peer's Location from an entry. If
// the entry has no remaining Locations after removal, drop it entirely
// so the PlaybackID/StreamID reverse indexes stop resolving.
func (r *StreamRegistry) withdrawFederatedSource(peerClusterID, internalName string) {
	r.mu.Lock()
	ce, ok := r.byInt[internalName]
	if !ok {
		r.mu.Unlock()
		return
	}
	if ce.entry.Locations[peerClusterID].SourceLeaseEpoch > 0 {
		r.mu.Unlock()
		return
	}
	if ce.entry.Locations != nil {
		delete(ce.entry.Locations, peerClusterID)
	}
	// A durable Location written after this withdrawal (the peer re-advertising through another
	// replica) is newer than the withdrawal and survives it.
	removals := map[string]time.Time{peerClusterID: time.Now()}
	identity := ce.entry
	identity.Locations = nil
	if len(ce.entry.Locations) == 0 {
		// Publish the durable withdrawal BEFORE evicting locally: a failed publish must leave the
		// (marked) entry behind so the sweeper retries it — evicting first would silently lose the
		// delete and let the durable value resurrect the entry on a later rehydrate. The store
		// deletes the source only when the withdrawn peer held its last durable Location.
		ce.pendingSourceDelete = true
		ce.pendingRemovals = removals
		r.mu.Unlock()
		if !r.publishSourceRemovals(identity, removals) {
			return // retained + marked; SweepStaleLocations retries the durable delete
		}
		r.mu.Lock()
		if cur, ok := r.byInt[internalName]; ok && cur.pendingSourceDelete && len(cur.entry.Locations) == 0 {
			delete(r.byInt, internalName)
			if cur.entry.StreamID != "" {
				delete(r.byID, cur.entry.StreamID)
			}
			if cur.entry.PlaybackID != "" {
				delete(r.byPlay, cur.entry.PlaybackID)
			}
		}
		r.mu.Unlock()
		return
	}
	ce.cached = time.Now()
	r.mu.Unlock()
	r.publishSourceRemovals(identity, removals)
}

// InvalidateArtifact drops cached artifact entries by any of (hash,
// internal_name). Called when Foghorn writes a new artifact row so the
// next lookup re-reads the row.
func (r *StreamRegistry) InvalidateArtifact(artifactHash, internalName string) {
	r.artifacts.mu.Lock()
	if artifactHash != "" {
		delete(r.artifacts.byHash, artifactHash)
		delete(r.artifacts.byProcessingKey, artifactHash)
	}
	if internalName != "" {
		delete(r.artifacts.byInternal, internalName)
	}
	r.artifacts.mu.Unlock()
	if artifactHash != "" {
		r.publishDeleteArtifact(artifactHash)
	}
}

// SnapshotArtifacts returns every cached artifact entry, deduplicated.
// Used by the /debug/stream-registry diagnostics endpoint.
func (r *StreamRegistry) SnapshotArtifacts() []ArtifactEntry {
	r.artifacts.mu.RLock()
	defer r.artifacts.mu.RUnlock()
	seen := make(map[string]struct{}, len(r.artifacts.byHash))
	out := make([]ArtifactEntry, 0, len(r.artifacts.byHash))
	for _, ce := range r.artifacts.byHash {
		if _, dup := seen[ce.entry.ArtifactHash]; dup {
			continue
		}
		seen[ce.entry.ArtifactHash] = struct{}{}
		out = append(out, ce.entry)
	}
	return out
}

func (r *StreamRegistry) lookupArtifact(m map[string]*cachedArtifact, key string) (ArtifactEntry, bool) {
	e, fresh, _ := r.lookupArtifactEntry(m, key)
	return e, fresh
}

// lookupArtifactEntry mirrors lookupEntry's fresh/stale classification for
// the artifact maps (stale entries are servable only when SQL re-hydration
// fails transiently).
func (r *StreamRegistry) lookupArtifactEntry(m map[string]*cachedArtifact, key string) (ArtifactEntry, bool, bool) {
	r.mu.RLock()
	ttl, staleMax := r.ttl, r.staleMax
	r.mu.RUnlock()
	r.artifacts.mu.RLock()
	defer r.artifacts.mu.RUnlock()
	ce, ok := m[key]
	if !ok {
		return ArtifactEntry{}, false, false
	}
	age := time.Since(ce.cached)
	fresh := age <= ttl
	stale := !fresh && age <= ttl+staleMax
	if !fresh && !stale {
		return ArtifactEntry{}, false, false
	}
	return ce.entry, fresh, stale
}

func (r *StreamRegistry) storeArtifact(e ArtifactEntry) {
	r.artifacts.mu.Lock()
	ce := &cachedArtifact{entry: e, cached: time.Now()}
	if e.ArtifactHash != "" {
		r.artifacts.byHash[e.ArtifactHash] = ce
	}
	if e.InternalName != "" {
		r.artifacts.byInternal[e.InternalName] = ce
	}
	if e.Kind == ArtifactKindProcessing && e.ArtifactHash != "" {
		r.artifacts.byProcessingKey[e.ArtifactHash] = ce
	}
	r.artifacts.mu.Unlock()
	r.publishUpsertArtifact(e)
}

func (r *StreamRegistry) hydrateArtifactFromSQL(ctx context.Context, db artifactDB, lookupBy, key string) (ArtifactEntry, error) {
	q := foghorndb.New(db)
	var row foghorndb.GetRegistryArtifactByHashRow
	var err error
	switch lookupBy {
	case "hash":
		row, err = q.GetRegistryArtifactByHash(ctx, key)
	case "internal":
		internal, qerr := q.GetRegistryArtifactByInternalName(ctx, sql.NullString{String: key, Valid: true})
		err = qerr
		row = foghorndb.GetRegistryArtifactByHashRow(internal)
	default:
		return ArtifactEntry{}, fmt.Errorf("stream_registry: unsupported artifact lookup %q", lookupBy)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ArtifactEntry{}, ErrUnknownArtifact
		}
		return ArtifactEntry{}, fmt.Errorf("stream_registry: artifact sql: %w", err)
	}
	kind := artifactKindFromType(row.ArtifactType)
	entry := ArtifactEntry{
		Kind:            kind,
		ArtifactHash:    row.ArtifactHash,
		InternalName:    row.InternalName,
		StreamID:        row.StreamID,
		StreamInternal:  row.StreamInternalName,
		TenantID:        row.TenantID,
		Status:          row.Status,
		Format:          row.Format,
		OriginClusterID: row.OriginClusterID,
		StorageCluster:  row.StorageClusterID,
		HasThumbnails:   row.HasThumbnails,
		RuntimeName:     artifactRuntimeName(kind, row.InternalName, row.ArtifactHash),
		HydratedAt:      time.Now(),
		HydrationSrc:    "sql_artifact",
	}
	r.storeArtifact(entry)
	return entry, nil
}

func (r *StreamRegistry) hydrateProcessingFromSQL(ctx context.Context, db artifactDB, artifactHash string) (ArtifactEntry, error) {
	row, err := foghorndb.New(db).GetRegistryProcessingJob(ctx, sql.NullString{String: artifactHash, Valid: true})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ArtifactEntry{}, ErrUnknownArtifact
		}
		return ArtifactEntry{}, fmt.Errorf("stream_registry: processing sql: %w", err)
	}
	entry := ArtifactEntry{
		Kind:         ArtifactKindProcessing,
		ArtifactHash: artifactHash,
		TenantID:     row.TenantID,
		Status:       row.Status,
		RuntimeName:  "processing+" + artifactHash,
		HydratedAt:   time.Now(),
		HydrationSrc: "sql_processing_job",
	}
	r.storeArtifact(entry)
	return entry, nil
}

func artifactKindFromType(artifactType string) ArtifactKind {
	switch artifacts.CanonicalByteKind(artifactType) {
	case "vod":
		return ArtifactKindVOD
	case "dvr":
		return ArtifactKindDVR
	case "clip":
		return ArtifactKindClip
	default:
		return 0
	}
}

func artifactRuntimeName(kind ArtifactKind, internalName, hash string) string {
	switch kind {
	case ArtifactKindVOD, ArtifactKindClip:
		if internalName == "" {
			return ""
		}
		return "vod+" + internalName
	case ArtifactKindDVR:
		if internalName == "" {
			return ""
		}
		return "dvr+" + internalName
	case ArtifactKindProcessing:
		if hash == "" {
			return ""
		}
		return "processing+" + hash
	default:
		return ""
	}
}
