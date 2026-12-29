package relay

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A whole local file of a VOD (chapters are VODs) is served only while it is
// the artifact's current version. An artifact replaced under its hash (a chapter
// finalized again, media an operator repaired) keeps its hash and its file
// name on every node, so the name alone cannot tell the versions apart; the
// size does, and it is what Foghorn and every node compare: Foghorn answers
// each relay resolve with the size of the current version
// (RelayResolveResponse.current_size_bytes), and the drop request of a
// replace names it too.
//
// The node that finalizes a chapter again writes and indexes the new version
// before Foghorn records it, so for a while Foghorn still names the previous
// size. A file this node just produced is therefore served as current for
// producedVersionWindow, unless Foghorn names another size through a replace
// notification after it was produced.

// versionFreshness bounds the age of the resolution that decides whether a
// whole local copy is current. Cached resolutions of a synced artifact live
// up to 48 minutes for their presigned URLs; a replace must not wait for them.
var versionFreshness = time.Minute

// producedVersionWindow is how long a file this node produced counts as the
// current version while Foghorn still names another size.
var producedVersionWindow = 10 * time.Minute

type producedVersion struct {
	hash string
	size uint64
	at   time.Time
}

// versionBook is what this node knows of artifacts' current versions besides
// Foghorn's resolutions: the files it produced itself and the sizes replace
// notifications named.
type versionBook struct {
	mu       sync.Mutex
	produced map[string]producedVersion // by local path
	told     map[string]uint64          // by kind/hash: the current size Foghorn last named
	// staleInFlight holds the kind/hash of stale copies whose drop runs.
	staleInFlight map[string]struct{}
	onStale       func(kind, hash string, currentSize uint64)
}

func newVersionBook() *versionBook {
	return &versionBook{
		produced:      map[string]producedVersion{},
		told:          map[string]uint64{},
		staleInFlight: map[string]struct{}{},
	}
}

// SetStaleCopyHandler installs what runs when the relay finds a whole local
// copy or block cache of a previous version: the node drops it (see
// handlers.DropReplacedVOD). One call per asset runs at a time.
func (s *Server) SetStaleCopyHandler(fn func(kind, hash string, currentSize uint64)) {
	s.versions.mu.Lock()
	defer s.versions.mu.Unlock()
	s.versions.onStale = fn
}

// NoteProducedVersion records that this node just wrote the file at path, of
// size bytes, as a new version of its artifact.
func (s *Server) NoteProducedVersion(path string, size uint64) {
	if path == "" || size == 0 {
		return
	}
	hash := hashFromFile(filepath.Base(path))
	s.versions.mu.Lock()
	defer s.versions.mu.Unlock()
	s.versions.produced[path] = producedVersion{hash: hash, size: size, at: time.Now()}
}

// NoteCurrentVersion records the size of an artifact's current version that
// a replace notification named, and drops the asset's cached resolutions so
// the next request asks Foghorn again. A file this node produced at another
// size is no longer current.
func (s *Server) NoteCurrentVersion(kind, hash string, size uint64) {
	if hash == "" || size == 0 {
		return
	}
	s.versions.mu.Lock()
	s.versions.told[kind+"/"+hash] = size
	for path, p := range s.versions.produced {
		if p.hash == hash && p.size != size {
			delete(s.versions.produced, path)
		}
	}
	s.versions.mu.Unlock()
	s.ForgetResolutions(kind, hash)
}

// producedCurrent reports whether the file at path, of size bytes, is a
// version this node produced within producedVersionWindow.
func (b *versionBook) producedCurrent(path string, size uint64, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.produced[path]
	if !ok {
		return false
	}
	if p.size != size || now.Sub(p.at) > producedVersionWindow {
		delete(b.produced, path)
		return false
	}
	return true
}

// learn records the current size Foghorn named for kind/hash. A produced file
// of that size needs no exception any more.
func (b *versionBook) learn(kind, hash string, size uint64) {
	if size == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.told[kind+"/"+hash] = size
	for path, p := range b.produced {
		if p.hash == hash && p.size == size {
			delete(b.produced, path)
		}
	}
}

func (b *versionBook) toldSize(kind, hash string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.told[kind+"/"+hash]
}

// currentSizeOf is the size of the current version a resolution names: the
// explicit current size, else, from a Foghorn that does not send it, the
// expected size of a playable stored object.
func currentSizeOf(res *ResolveResult) uint64 {
	if res == nil {
		return 0
	}
	if res.CurrentSizeBytes > 0 {
		return res.CurrentSizeBytes
	}
	if res.State == ipcpb.AssetState_ASSET_STATE_PLAYABLE && res.MediaPresignedURL != "" {
		return res.ExpectedSizeBytes
	}
	return 0
}

// versionResolution returns a resolution of rc at most versionFreshness old:
// the cached one when it is, else a fresh one from Foghorn, which is cached
// for the requests that follow. nil when Foghorn could not answer.
func (s *Server) versionResolution(rc ResolveContext) *ResolveResult {
	res, err := s.versionResolutionOrCached(rc)
	if err != nil {
		return nil
	}
	return res
}

// versionResolutionOrCached is the resolution a VOD media request
// serves from: one at most versionFreshness old, so a resolution cached before
// a replace does not keep serving the previous stored object. Other kinds use
// the cache for as long as it is fresh. A block cache of another size than
// the current version is handed to the stale-copy handler.
func (s *Server) versionResolutionOrCached(rc ResolveContext) (*ResolveResult, error) {
	if rc.AssetKind != "vod" {
		return s.resolveCached(rc)
	}
	if r, ok := s.cache.Get(rc.AssetKind, rc.AssetHash, rc.Ext); ok && time.Since(r.cachedAt) <= versionFreshness {
		return r, nil
	}
	res, err := s.resolver.Resolve(rc)
	if err != nil {
		return nil, err
	}
	if res.cachedAt.IsZero() {
		res.cachedAt = time.Now()
	}
	s.cache.Put(rc.AssetKind, rc.AssetHash, rc.Ext, res)
	if current := currentSizeOf(res); current > 0 {
		s.versions.learn(rc.AssetKind, rc.AssetHash, current)
		s.checkBlockCacheVersion(rc, current)
	}
	return res, nil
}

// checkBlockCacheVersion hands a block cache of rc's artifact whose blocks are
// of another size than the current version to the stale-copy handler, so the
// streams that read them stop with it.
func (s *Server) checkBlockCacheVersion(rc ResolveContext, current uint64) {
	var mediaPath string
	switch rc.AssetKind {
	case "vod":
		mediaPath = s.canonicalFilePath("vod", rc.AssetHash+rc.Ext)
	default:
		return
	}
	meta, err := NewBlockStore(mediaPath, s.blockSize).LoadMeta()
	if err != nil || meta.TotalSize <= 0 {
		return
	}
	s.staleBlocksFound(rc.AssetKind, rc.AssetHash, uint64(meta.TotalSize), current)
}

// currentVersionSize is the size of the artifact's current version as far as
// this node knows it, 0 when nothing names one.
func (s *Server) currentVersionSize(rc ResolveContext) uint64 {
	if size := currentSizeOf(s.versionResolution(rc)); size > 0 {
		s.versions.learn(rc.AssetKind, rc.AssetHash, size)
		return size
	}
	return s.versions.toldSize(rc.AssetKind, rc.AssetHash)
}

// localCopyCurrent reports whether the whole local file at localPath is the
// current version of rc's artifact. A copy of another size than the one
// Foghorn names is a previous version: the stale-copy handler drops it and the
// caller treats the file as absent. With no size known the copy is served.
func (s *Server) localCopyCurrent(rc ResolveContext, localPath string) bool {
	if rc.AssetKind != "vod" {
		return true
	}
	info, err := os.Stat(localPath)
	if err != nil || !info.Mode().IsRegular() {
		return true
	}
	size := uint64(info.Size()) //nolint:gosec // file sizes are non-negative
	if s.versions.producedCurrent(localPath, size, time.Now()) {
		return true
	}
	current := s.currentVersionSize(rc)
	if current == 0 || current == size {
		return true
	}
	if s.logger != nil {
		s.logger.WithFields(logging.Fields{
			"asset_kind": rc.AssetKind, "asset_hash": rc.AssetHash, "local_path": localPath,
			"local_size_bytes": size, "current_size_bytes": current,
		}).Warn("relay not serving a local copy of a previous version of the artifact")
	}
	relayStaleCopies.WithLabelValues("whole_file").Inc()
	s.staleCopyFound(rc.AssetKind, rc.AssetHash, current)
	return false
}

// staleBlocksFound runs the stale-copy handler for a block cache whose meta
// names another size than the current version.
func (s *Server) staleBlocksFound(kind, hash string, cachedSize, currentSize uint64) {
	if cachedSize == 0 || currentSize == 0 || cachedSize == currentSize || kind != "vod" {
		return
	}
	relayStaleCopies.WithLabelValues("block_cache").Inc()
	s.staleCopyFound(kind, hash, currentSize)
}

func (s *Server) staleCopyFound(kind, hash string, currentSize uint64) {
	key := kind + "/" + hash
	s.versions.mu.Lock()
	fn := s.versions.onStale
	if fn == nil {
		s.versions.mu.Unlock()
		return
	}
	if _, running := s.versions.staleInFlight[key]; running {
		s.versions.mu.Unlock()
		return
	}
	s.versions.staleInFlight[key] = struct{}{}
	s.versions.mu.Unlock()
	go func() {
		defer func() {
			s.versions.mu.Lock()
			delete(s.versions.staleInFlight, key)
			s.versions.mu.Unlock()
		}()
		fn(kind, hash, currentSize)
	}()
}
