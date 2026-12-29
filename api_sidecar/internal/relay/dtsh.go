package relay

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/gin-gonic/gin"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
)

// dtshFetchTimeout bounds an upstream sidecar fetch below Mist's 5 s read
// timeout. Unlike a media read, a sidecar read Mist cannot complete only makes
// it generate the index itself, so answering fast is always safe.
var dtshFetchTimeout = 4 * time.Second

// dtshReadStall is how long a sidecar body read may wait for a byte before the
// fetch resumes from the copied byte. It is shorter than the media read-stall
// bound because Mist gets no sidecar byte until the whole sidecar is fetched,
// so detection and every resume share the one dtshFetchTimeout budget.
var dtshReadStall = dtshFetchTimeout / 4

// maxSidecarFetchResumes bounds how often one sidecar fetch is requested again
// after its body stalled or broke.
const maxSidecarFetchResumes = 2

// maxSidecarBytes bounds one sidecar, which is held in memory until it is
// validated. The index of a full day of 60 fps media is about 100 MiB; an
// upstream that sends more, which can be another tenant's node, is refused.
var maxSidecarBytes int64 = 256 << 20

// serveSidecarGetWithStream handles GET/HEAD for sidecar requests.
// Mist computes the dtsh URL as source + ".dtsh"; the relay must
// respond even before any local dtsh exists so Mist can decide whether
// to generate one.
//
// Branches:
//  1. Local dtsh present → http.ServeContent (sendfile, range support).
//  2. Cold + Foghorn has dtsh_presigned_get (or a peer relay URL) → one
//     shared, deadline-bound upstream fetch per sidecar: GET downloads,
//     validates and caches it; HEAD only learns its size.
//  3. No dtsh anywhere, or the store reports it missing or invalid → 404
//     (triggers Mist to generate + PUT it).
//  4. The store did not answer usably in time → 503 with Retry-After.
//
// streamInternal is the path-encoded stream context for clip URLs
// (clip/<stream>/<file>.dtsh). It selects the nested sidecar layout so
// generated sidecars land next to the clip's media file.
func (s *Server) serveSidecarGetWithStream(c *gin.Context, kind, hash, file, streamInternal string) {
	forceCloseForMistReader(c)

	localPath := s.canonicalFilePath(kind, file)
	if nestedPath := s.nestedSidecarPathFor(kind, file, streamInternal); nestedPath != "" {
		localPath = nestedPath
	}

	mediaFile := strings.TrimSuffix(file, ".dtsh")
	ext := filepath.Ext(mediaFile)
	rc := ResolveContext{
		Ctx:       c.Request.Context(),
		AssetKind: kind,
		AssetHash: hash,
		Ext:       ext,
		Hint:      ipcpb.RelayResolveRequest_RELAY_HINT_RANDOM_ACCESS,
	}

	// The index next to a whole copy of a previous version describes that
	// copy's bytes; neither is used, and the stored index is checked against
	// the current version only.
	mediaCurrent := s.localCopyCurrent(rc, strings.TrimSuffix(localPath, ".dtsh"))
	if info, err := os.Stat(localPath); mediaCurrent && err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		if err := dtsh.ValidateFile(localPath); err != nil {
			if s.logger != nil {
				s.logger.WithError(err).WithField("local_path", localPath).Warn("relay warm dtsh invalid; removing and returning generation signal")
			}
			_ = os.Remove(localPath)
			c.Status(http.StatusNotFound)
			return
		}
		if reason := s.localSidecarSuperseded(rc, localPath); reason != "" {
			if s.logger != nil {
				s.logger.WithFields(logging.Fields{"local_path": localPath, "reason": reason}).Warn("relay local dtsh describes other media bytes; removing it")
			}
			_ = os.Remove(localPath)
		} else {
			f, err := os.Open(localPath)
			if err != nil {
				if s.logger != nil {
					s.logger.WithError(err).WithField("local_path", localPath).Debug("relay warm dtsh open failed; returning generation signal")
				}
				c.Status(http.StatusNotFound)
				return
			}
			defer f.Close()
			noteProcessingInputHeader(kind, hash, localPath)
			http.ServeContent(c.Writer, c.Request, filepath.Base(localPath), info.ModTime(), f)
			return
		}
	}

	res, err := s.resolveCached(rc)
	if err != nil {
		if s.logger != nil {
			s.logger.WithError(err).WithField("asset_hash", hash).Debug("relay dtsh resolve failed; returning generation signal")
		}
		c.Status(http.StatusNotFound)
		return
	}
	source := s.sidecarSource(res)
	if source.url != "" && mediaCurrent {
		if reason := storedSidecarDescribesOtherMedia(localPath, res); reason != "" {
			if s.logger != nil {
				s.logger.WithFields(logging.Fields{"asset_hash": hash, "reason": reason}).Warn("relay not serving the stored index for this node's media file; returning generation signal")
			}
			dtshGeneration.WithLabelValues("lazy_404", "ok").Inc()
			c.Status(http.StatusNotFound)
			return
		}
	}
	if source.url == "" {
		// No sidecar anywhere yet. 404 is the signal for Mist to generate
		// one and PUT it back. Generation reads the whole media file, so each
		// one is logged.
		dtshGeneration.WithLabelValues("lazy_404", "ok").Inc()
		if s.logger != nil {
			s.logger.WithField("asset_hash", hash).WithField("reason", "no stored index").Info("relay returning dtsh generation signal")
		}
		c.Status(http.StatusNotFound)
		return
	}

	// Requests share a fetch only under the same address policy.
	key := func(source upstreamTarget) string {
		return fmt.Sprintf("%s|%s|%s|%s|%p", c.Request.Method, kind, streamInternal, file, source.client)
	}
	fetchFrom := func(source upstreamTarget) func(context.Context) sidecarFetchResult {
		if c.Request.Method == http.MethodHead {
			return func(ctx context.Context) sidecarFetchResult {
				return probeSidecarSize(ctx, source)
			}
		}
		return func(ctx context.Context) sidecarFetchResult {
			return s.fetchSidecarBody(ctx, source, localPath)
		}
	}
	result, err := s.sidecarFetches.do(c.Request.Context(), key(source), fetchFrom(source))
	if err != nil {
		return // the reader left while another request's fetch ran
	}
	// An upstream that refuses the resolved credential (expired presigned
	// URL, dead peer grant) gets one more fetch on a renewed resolution.
	if result.authRefused {
		if fresh, ok := s.resolveRenewer(c.Request.Context(), kind, hash, ext)(res); ok {
			if source = s.sidecarSource(fresh); source.url != "" {
				result, err = s.sidecarFetches.do(c.Request.Context(), key(source), fetchFrom(source))
				if err != nil {
					return
				}
			}
		}
	}

	switch result.status {
	case http.StatusOK:
	case http.StatusNotFound:
		// The store reports no sidecar, or one that does not validate: Mist
		// generates a fresh one and PUTs it back.
		if s.logger != nil {
			s.logger.WithField("asset_hash", hash).WithField("reason", result.reason).Info("relay returning dtsh generation signal")
		}
		c.Status(http.StatusNotFound)
		return
	default:
		if result.staleResolve {
			s.cache.Delete(kind, hash, ext)
		}
		if s.logger != nil {
			s.logger.WithField("asset_hash", hash).WithField("reason", result.reason).Warn("relay dtsh fetch failed; answering retry-later")
		}
		dtshGeneration.WithLabelValues("fetch", "unavailable").Inc()
		c.Writer.Header().Set("Retry-After", "5")
		c.Status(http.StatusServiceUnavailable)
		return
	}

	for _, h := range []string{"Content-Type", "ETag", "Last-Modified"} {
		if v := result.header.Get(h); v != "" {
			c.Writer.Header().Set(h, v)
		}
	}
	c.Writer.Header().Set("Accept-Ranges", "bytes")
	c.Writer.Header().Set("Content-Length", strconv.FormatInt(result.size, 10))
	c.Writer.WriteHeader(http.StatusOK)
	if c.Request.Method == http.MethodHead {
		return
	}
	noteProcessingInputHeaderBytes(kind, hash, result.body)
	if _, writeErr := c.Writer.Write(result.body); writeErr != nil && s.logger != nil {
		s.logger.WithError(writeErr).Debug("relay dtsh stream aborted")
	}
}

// localSidecarSuperseded reports why the index at sidecarPath does not describe
// the media this node now serves for the asset, or "" when it does or that is
// not known. Mist reads media through the relay, so its own check of a header
// against its source file never runs; this is that check.
//
// With the full media file on disk the index must not be older than the file:
// every writer of a node's media file indexes it after writing it, so an older
// index belongs to bytes the file no longer holds (a chapter finalized again).
// Without the file, the index was cached with blocks of one stored object. A
// resolution that names another object (a newer version is published under its
// own key) means the cached index, like the blocks, is of the previous bytes.
// An unknown object or an unanswered resolve keeps the cached index.
func (s *Server) localSidecarSuperseded(rc ResolveContext, sidecarPath string) string {
	mediaPath := strings.TrimSuffix(sidecarPath, ".dtsh")
	if media, err := os.Stat(mediaPath); err == nil && media.Mode().IsRegular() {
		if dtsh.OlderThanMedia(sidecarPath, mediaPath) {
			return "index older than its media file"
		}
		return ""
	}
	meta, err := NewBlockStore(mediaPath, s.blockSize).LoadMeta()
	if err != nil {
		return ""
	}
	res, err := s.resolveCached(rc)
	if err != nil || res == nil {
		return ""
	}
	if !sameObject(meta.Object, res.objectIdentity()) {
		return "index cached from a superseded stored object"
	}
	if res.ExpectedSizeBytes > 0 && meta.TotalSize != int64(res.ExpectedSizeBytes) {
		return "index cached for media of another size"
	}
	return ""
}

// storedSidecarDescribesOtherMedia reports why the stored index a resolution
// names cannot describe the whole media file this node holds for the asset, or
// "" when it can or the node holds no whole file. A node writes its own media
// file (a chapter finalized again) and indexes it before Foghorn records the
// new version, so the resolution can still name the previous version's object
// and index. Only an index of an object of the file's exact size is used; any
// other index is the previous bytes' and Mist indexes the file itself.
func storedSidecarDescribesOtherMedia(sidecarPath string, res *ResolveResult) string {
	media, err := os.Stat(strings.TrimSuffix(sidecarPath, ".dtsh"))
	if err != nil || !media.Mode().IsRegular() {
		return ""
	}
	if res.ExpectedSizeBytes == 0 {
		return "stored object size unknown"
	}
	if int64(res.ExpectedSizeBytes) != media.Size() {
		return fmt.Sprintf("stored object is %d bytes, local media file %d bytes", res.ExpectedSizeBytes, media.Size())
	}
	return ""
}

// sidecarSource is where a resolution's sidecar is fetched from: S3 (synced)
// first, else a peer relay holding the hot sidecar (origin node, not yet
// S3-synced). Foghorn sets at most one of these per resolve. The grant is
// only set on the peer path; it authorizes both the media and its .dtsh path,
// validated online by the origin edge's Foghorn. The client follows the URL
// that is used here, which can be of another kind than the media's.
func (s *Server) sidecarSource(res *ResolveResult) upstreamTarget {
	if res.DtshPresignedGet != "" {
		return upstreamTarget{url: res.DtshPresignedGet, client: s.httpc}
	}
	return upstreamTarget{url: res.PeerRelayDtshURL, grantID: res.PeerRelayGrantID, client: s.peerClient(res.PeerRelayPrivateAllowed)}
}

// sidecarFetchResult is the outcome of one upstream sidecar fetch, shared by
// every request that waited on it. status is 200 (body or size known), 404
// (the store has no valid sidecar) or 503 (the store did not answer usably).
type sidecarFetchResult struct {
	status int
	body   []byte
	size   int64
	header http.Header
	reason string
	// staleResolve marks a failure that may come from the resolved URL itself
	// (expired presign, dead peer grant, unreachable upstream).
	staleResolve bool
	// authRefused marks an upstream 401/403: the resolved credential itself
	// was refused.
	authRefused bool
}

// sidecarFetchGroup runs one upstream fetch per sidecar request key at a
// time. Each fetch is bounded by dtshFetchTimeout, below Mist's 5 s read
// timeout (mistserver lib/downloader.cpp dataTimeout), so Mist gets an
// answer instead of timing out and retrying into the same stall. A fetch runs
// detached from the request that started it: requests that joined it still
// get its result when that request's reader leaves.
type sidecarFetchGroup struct {
	mu       sync.Mutex
	inflight map[string]*sidecarFetchCall
}

type sidecarFetchCall struct {
	done   chan struct{}
	result sidecarFetchResult
}

func (g *sidecarFetchGroup) do(ctx context.Context, key string, fetch func(context.Context) sidecarFetchResult) (sidecarFetchResult, error) {
	g.mu.Lock()
	if call, ok := g.inflight[key]; ok {
		g.mu.Unlock()
		select {
		case <-call.done:
			return call.result, nil
		case <-ctx.Done():
			return sidecarFetchResult{}, ctx.Err()
		}
	}
	if g.inflight == nil {
		g.inflight = make(map[string]*sidecarFetchCall)
	}
	call := &sidecarFetchCall{done: make(chan struct{})}
	g.inflight[key] = call
	g.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(context.Background(), dtshFetchTimeout)
	call.result = fetch(fetchCtx)
	cancel()

	g.mu.Lock()
	delete(g.inflight, key)
	g.mu.Unlock()
	close(call.done)
	return call.result, nil
}

// sidecarFetchFailure classifies an upstream sidecar answer that is not a
// sidecar. Only a store that reports the object missing is a 404.
func sidecarFetchFailure(statusCode int) sidecarFetchResult {
	if statusCode == http.StatusNotFound || statusCode == http.StatusGone {
		return sidecarFetchResult{status: http.StatusNotFound, reason: fmt.Sprintf("upstream status %d", statusCode)}
	}
	return sidecarFetchResult{
		status:       http.StatusServiceUnavailable,
		reason:       fmt.Sprintf("upstream status %d", statusCode),
		staleResolve: isAuthStatus(statusCode),
		authRefused:  isAuthStatus(statusCode),
	}
}

func newSidecarRequest(ctx context.Context, fetchURL, bearer string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req, nil
}

// fetchSidecarBody downloads and validates the whole sidecar, and caches a
// valid one at localPath (tmpfile, then atomic rename) so a half-written file
// never ends up at the canonical path. A body that stalls or breaks is
// requested again from the first byte not yet copied.
func (s *Server) fetchSidecarBody(ctx context.Context, source upstreamTarget, localPath string) sidecarFetchResult {
	var (
		body   []byte
		header http.Header
	)
	for resumes := 0; ; resumes++ {
		attempt, err := s.readSidecarAttempt(ctx, source, body)
		if attempt.failure != nil {
			return *attempt.failure
		}
		body = attempt.body
		if header == nil {
			header = attempt.header
		}
		if err == nil {
			break
		}
		if ctx.Err() != nil || resumes >= maxSidecarFetchResumes {
			return sidecarFetchResult{status: http.StatusServiceUnavailable, reason: err.Error()}
		}
		if s.logger != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"sidecar_offset": len(body),
				"resume":         resumes + 1,
			}).Warn("relay dtsh upstream body failed; resuming from the last copied byte")
		}
	}
	if validateErr := dtsh.Validate(body); validateErr != nil {
		return sidecarFetchResult{status: http.StatusNotFound, reason: "invalid sidecar: " + validateErr.Error()}
	}
	s.cacheSidecar(localPath, body)
	return sidecarFetchResult{status: http.StatusOK, body: body, size: int64(len(body)), header: header}
}

// sidecarAttempt is one upstream request of a sidecar fetch. failure ends the
// fetch with that result; otherwise body holds every byte copied so far.
type sidecarAttempt struct {
	body    []byte
	header  http.Header
	failure *sidecarFetchResult
}

// readSidecarAttempt requests the sidecar from byte len(copied) on and appends
// what arrives. The returned error is a body read that failed after the
// request was answered, which the caller may resume. An upstream that ignores
// the resume Range and answers 200 restarts the copy from byte zero.
func (s *Server) readSidecarAttempt(ctx context.Context, source upstreamTarget, copied []byte) (sidecarAttempt, error) {
	attemptCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	fail := func(r sidecarFetchResult) (sidecarAttempt, error) {
		return sidecarAttempt{body: copied, failure: &r}, nil
	}
	req, err := newSidecarRequest(attemptCtx, source.url, source.grantID)
	if err != nil {
		return fail(sidecarFetchResult{status: http.StatusServiceUnavailable, reason: err.Error(), staleResolve: true})
	}
	from := len(copied)
	if from > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	resp, err := doUpstream(source.client, req)
	if err != nil {
		reason := err.Error()
		if from > 0 {
			reason = fmt.Sprintf("resume at sidecar offset %d: %s", from, reason)
		}
		return fail(sidecarFetchResult{status: http.StatusServiceUnavailable, reason: reason, staleResolve: from == 0})
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return fail(sidecarFetchFailure(resp.StatusCode))
	}
	if from > 0 {
		switch {
		case resp.StatusCode == http.StatusOK:
			copied = copied[:0]
		case resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", from)):
			return fail(sidecarFetchResult{status: http.StatusServiceUnavailable, reason: fmt.Sprintf("sidecar resume answered %d Content-Range %q, want start %d", resp.StatusCode, resp.Header.Get("Content-Range"), from)})
		}
	}
	body := &stallBoundBody{body: resp.Body, ctx: attemptCtx, cancel: cancel, stall: dtshReadStall}
	room := maxSidecarBytes - int64(len(copied))
	rest, readErr := io.ReadAll(io.LimitReader(body, room+1))
	if int64(len(rest)) > room {
		return fail(sidecarFetchResult{status: http.StatusNotFound, reason: fmt.Sprintf("upstream sidecar is larger than %d bytes", maxSidecarBytes)})
	}
	return sidecarAttempt{body: append(copied, rest...), header: resp.Header}, readErr
}

// probeSidecarSize answers a HEAD from a one-byte ranged read; a presigned GET
// URL is not valid for an upstream HEAD. The body is validated when it is read.
func probeSidecarSize(ctx context.Context, source upstreamTarget) sidecarFetchResult {
	req, err := newSidecarRequest(ctx, source.url, source.grantID)
	if err != nil {
		return sidecarFetchResult{status: http.StatusServiceUnavailable, reason: err.Error(), staleResolve: true}
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := doUpstream(source.client, req)
	if err != nil {
		return sidecarFetchResult{status: http.StatusServiceUnavailable, reason: err.Error(), staleResolve: true}
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4*1024)); err != nil {
		return sidecarFetchResult{status: http.StatusServiceUnavailable, reason: err.Error()}
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return sidecarFetchFailure(resp.StatusCode)
	}
	size := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		total, ok := totalFromContentRange(resp.Header.Get("Content-Range"))
		if !ok {
			return sidecarFetchResult{status: http.StatusServiceUnavailable, reason: "sidecar size probe missing Content-Range total"}
		}
		size = total
	}
	if size <= 0 {
		return sidecarFetchResult{status: http.StatusNotFound, reason: "empty sidecar"}
	}
	return sidecarFetchResult{status: http.StatusOK, size: size, header: resp.Header}
}

func (s *Server) cacheSidecar(localPath string, body []byte) {
	if mkErr := os.MkdirAll(filepath.Dir(localPath), 0o755); mkErr != nil {
		return
	}
	tmp := localPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, localPath); err != nil && s.logger != nil {
		s.logger.WithError(err).Debug("relay dtsh rename failed")
	}
}

// putSidecar handles PUT /internal/artifact/<kind>/<file>.dtsh without a
// stream context. Wraps putSidecarWithStream with streamInternal="".
func (s *Server) putSidecar(c *gin.Context, kind string) {
	s.putSidecarWithStream(c, kind, "")
}

// putClipRoute dispatches PUT /clip/* by path shape (flat
// clip/<file>.dtsh vs stream-scoped clip/<stream>/<file>.dtsh), the
// PUT counterpart to serveClipRoute. See parseClipWildcardPath for
// the shape rules.
func (s *Server) putClipRoute(c *gin.Context) {
	stream, file := parseClipWildcardPath(c.Param("path"))
	if file == "" {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Params = append(c.Params, gin.Param{Key: "file", Value: file})
	s.putSidecarWithStream(c, "clip", stream)
}

// putSidecarWithStream handles PUT /internal/artifact/.../<file>.dtsh from
// Mist's externalWriter path. The body is written to local disk under the
// canonical sidecar path (tmpfile → fsync → atomic rename); for stream-scoped
// clips this is the nested clips/<stream>/<file> path so the sidecar lands next
// to the writer's media file. Mist gets 200 OK as soon as this completes, and
// the next cold playback on this node skips header generation. Durable storage
// of the index is the freeze subsystem's responsibility: OnLocalDtshGenerated
// hands the local file to it so Foghorn drives the verified, attempt-scoped
// staged publication. The relay never writes the .dtsh to S3 directly.
func (s *Server) putSidecarWithStream(c *gin.Context, kind, streamInternal string) {
	forceCloseForMistReader(c)

	file := strings.Trim(c.Param("file"), "/")
	if !safeRelayPathSegment(file) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if !strings.HasSuffix(file, ".dtsh") {
		c.AbortWithStatus(http.StatusMethodNotAllowed)
		return
	}
	hash := hashFromFile(file)
	if hash == "" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	localPath := s.canonicalFilePath(kind, file)
	if nested := s.nestedSidecarPathFor(kind, file, streamInternal); nested != "" {
		localPath = nested
	}
	// An index stored next to a whole copy of a previous version would be
	// taken for that copy's index; the copy is dropped, the index not kept.
	mediaRC := ResolveContext{Ctx: c.Request.Context(), AssetKind: kind, AssetHash: hash, Ext: filepath.Ext(strings.TrimSuffix(file, ".dtsh")),
		Hint: ipcpb.RelayResolveRequest_RELAY_HINT_RANDOM_ACCESS}
	if !s.localCopyCurrent(mediaRC, strings.TrimSuffix(localPath, ".dtsh")) {
		c.String(http.StatusConflict, "the media file next to this index is a previous version")
		return
	}
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		s.serverError(c, "mkdir sidecar dir", err)
		return
	}
	tmp := localPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		s.serverError(c, "create sidecar tmp", err)
		return
	}
	written, err := io.Copy(f, c.Request.Body)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		if s.logger != nil {
			s.logger.WithError(err).WithField("local_path", localPath).Warn("relay sidecar PUT body ended before a durable sidecar could be written")
		}
		c.String(http.StatusBadRequest, "incomplete sidecar body")
		return
	}
	if written == 0 {
		_ = f.Close()
		_ = os.Remove(tmp)
		if s.logger != nil {
			s.logger.WithField("local_path", localPath).Warn("relay sidecar PUT body was empty")
		}
		c.String(http.StatusBadRequest, "empty sidecar body")
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		s.serverError(c, "fsync sidecar", err)
		return
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		s.serverError(c, "close sidecar", err)
		return
	}
	if err := dtsh.ValidateFile(tmp); err != nil {
		_ = os.Remove(tmp)
		if s.logger != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"local_path":     localPath,
				"bytes_received": written,
				"content_length": c.Request.ContentLength,
			}).Warn("relay sidecar PUT contained invalid dtsh")
		}
		c.String(http.StatusBadRequest, "invalid sidecar body")
		return
	}
	// A sidecar written over other bytes of the same media is reported as a
	// replacement, which Foghorn stores even over a stored index of its version:
	// MistServer reads its media again only when it rejected the sidecar it had.
	replaced := sidecarDiffers(localPath, tmp)
	if err := os.Rename(tmp, localPath); err != nil {
		s.serverError(c, "rename sidecar", err)
		return
	}
	noteProcessingInputHeader(kind, hash, localPath)

	// Persisting the freshly-generated .dtsh to durable storage is the freeze subsystem's job, via the
	// server-assigned STAGED publication: OnLocalDtshGenerated reports the index, also when the media is only
	// in storage, and Foghorn drives a verified, attempt-scoped TriggerDtshSync. The relay does
	// NOT upload the .dtsh directly — a direct PUT to a fixed key wrote an unverified, untracked object whose
	// synthesized completion matched no persisted attempt.
	if s.freeze != nil {
		s.freeze.OnLocalDtshGenerated(kind, hash, localPath, replaced)
	}
	dtshGeneration.WithLabelValues("putback", "ok").Inc()
	c.Writer.Header().Set("Content-Length", "0")
	c.Status(http.StatusOK)
}

// sidecarDiffers reports whether a sidecar exists at current and holds other
// bytes than the one at next.
func sidecarDiffers(current, next string) bool {
	before, err := os.ReadFile(current)
	if err != nil {
		return false
	}
	after, err := os.ReadFile(next)
	if err != nil {
		return false
	}
	return !bytes.Equal(before, after)
}

// nestedSidecarPathFor returns the nested clip-writer sidecar path
// (storage/clips/<stream>/<file>) when kind=="clip" and a stream context
// is supplied (path-encoded segment from the /clip/:stream/:file route).
// Empty for other kinds or when no stream is supplied — caller falls
// back to the flat sidecar path.
func (s *Server) nestedSidecarPathFor(kind, file, streamInternal string) string {
	if kind != "clip" || streamInternal == "" {
		return ""
	}
	return filepath.Join(s.basePath, "clips", streamInternal, file)
}
