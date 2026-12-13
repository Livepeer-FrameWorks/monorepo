package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	"frameworks/api_assets/internal/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/assetview"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mediakeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/monitoring"
)

const (
	defaultAssetCacheMaxAge = 30 * time.Second
	liveSpriteCacheMaxAge   = 30 * time.Second
)

type assetPolicy struct {
	contentType  string
	cacheControl string
	cacheMaxAge  time.Duration
}

var allowedFiles = map[string]assetPolicy{
	"poster.jpg": {
		contentType:  "image/jpeg",
		cacheControl: "public, max-age=30",
		cacheMaxAge:  defaultAssetCacheMaxAge,
	},
	"sprite.jpg": {
		contentType:  "image/jpeg",
		cacheControl: "public, no-cache",
		cacheMaxAge:  liveSpriteCacheMaxAge,
	},
	"sprite.vtt": {
		contentType:  "text/vtt; charset=utf-8",
		cacheControl: "public, no-cache",
		cacheMaxAge:  liveSpriteCacheMaxAge,
	},
}

type S3Config struct {
	Bucket               string
	Prefix               string
	Region               string
	Endpoint             string
	AccessKey            string
	SecretKey            string
	ServiceToken         string
	ServiceTokenAccepted string
}

// S3Getter abstracts the S3 GetObject call for testability.
type S3Getter interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// AssetHandler is a dumb static-object server over ONE immutable S3 backend: a request path maps DETERMINISTICALLY to
// an object key, which it streams and caches. It performs no version resolution, no Foghorn call, and knows nothing
// about tenants, catalogs, or publication — see docs/architecture/thumbnails.md.
type AssetHandler struct {
	s3                   S3Getter
	bucket               string
	prefix               string
	serviceToken         string // gates the internal cache-invalidation endpoint only
	serviceTokenAccepted string
	cache                *cache.LRU
	logger               logging.Logger

	cacheHits   prometheus.Counter
	cacheMisses prometheus.Counter
	s3Errors    prometheus.Counter
	// storeProbes counts sentinel probe outcomes by result (ok, unavailable, refused); nil-safe.
	storeProbes *prometheus.CounterVec

	storeState storeProbeState

	// withheld lists the asset keys served only with an operator view grant.
	withheld WithheldAssets

	// storeProbeFn overrides the sentinel read (test seam); nil in production, where probeStore performs the real
	// bounded GetObject against the immutable backend.
	storeProbeFn func(ctx context.Context) error
	// now overrides the clock for readiness-window tests; nil in production.
	now func() time.Time
}

func NewAssetHandler(cfg S3Config, lru *cache.LRU, logger logging.Logger, cacheHits, cacheMisses, s3Errors prometheus.Counter) (*AssetHandler, error) {
	var opts []func(*awsconfig.LoadOptions) error
	opts = append(opts, awsconfig.WithRegion(cfg.Region))

	if cfg.AccessKey != "" && cfg.SecretKey != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	var s3Opts []func(*s3.Options)
	if cfg.Endpoint != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.UsePathStyle = true
			// S3-compatible stores return no checksums; with default validation the SDK
			// logs a skipped-validation warning on every read, including each readiness probe.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		})
	}

	client := s3.NewFromConfig(awsCfg, s3Opts...)

	// SERVICE_TOKEN gates only the internal cache-invalidation endpoint; without it that route is unregistered and
	// Chandler self-heals published/deleted objects via the object cache TTL. Serving does not need the token.
	if strings.TrimSpace(cfg.ServiceToken) == "" {
		logger.Warn("Chandler started WITHOUT SERVICE_TOKEN: the internal cache-invalidation endpoint is disabled; published/deleted objects self-heal via the cache TTL instead of an immediate push.")
	}

	return &AssetHandler{
		s3:                   client,
		bucket:               cfg.Bucket,
		prefix:               cfg.Prefix,
		serviceToken:         cfg.ServiceToken,
		serviceTokenAccepted: cfg.ServiceTokenAccepted,
		cache:                lru,
		logger:               logger,
		cacheHits:            cacheHits,
		cacheMisses:          cacheMisses,
		s3Errors:             s3Errors,
	}, nil
}

func (h *AssetHandler) RegisterRoutes(router *gin.Engine) {
	// /assets/{assetKey}/{file} is Chandler's SOLE public contract: it maps DETERMINISTICALLY to the object key
	// thumbnails/{assetKey}/{file} and serves it, with no version resolution and no Foghorn call. No other route
	// (e.g. a namespaced /static/{ns}/…) is registered — Chandler serves only /assets. See
	// docs/architecture/thumbnails.md.
	router.OPTIONS("/assets/:assetKey/:file", h.handleAssetOptions)
	router.GET("/assets/:assetKey/:file", h.handleGetAsset)
	router.HEAD("/assets/:assetKey/:file", h.handleGetAsset)
	if h.serviceToken != "" {
		tokens := auth.ServiceTokens{Current: h.serviceToken, Accepted: h.serviceTokenAccepted}
		router.POST("/internal/assets/cache/invalidate", tokens.Middleware(), h.handleInvalidateCache)
	}
}

const (
	// storeProbeInterval is how often the background probe reads the readiness sentinel.
	storeProbeInterval = 5 * time.Second
	// storeProbeTimeout bounds one sentinel read.
	storeProbeTimeout = 2 * time.Second
	// storeReadinessWindow is how long one successful sentinel read keeps the instance ready. It spans several probe
	// intervals, so a single stalled or failed read does not flip readiness; only a store that stays unreadable for
	// the whole window does.
	storeReadinessWindow = 20 * time.Second
)

// storeProbeState is the outcome of the background sentinel probe that /ready reports.
type storeProbeState struct {
	mu          sync.Mutex
	lastSuccess time.Time
	lastErr     error
	failing     bool
	// warned records that the current outage outlived storeReadinessWindow and was logged.
	warned bool
	// lastErrRefused records whether lastErr was the store refusing this instance (see storeRefusedRead) rather
	// than the store being slow or unreachable.
	lastErrRefused bool
}

// StoreReadinessCheck reports whether this Chandler can read its immutable backend, the only thing a static-object
// server needs to prove before serving. Registered on the service ReadinessChecker, it answers from the state
// RunStoreProbe records and never touches the object store itself, so /ready stays fast whatever the store's
// latency. It involves no resolver, no Foghorn, and no publication state (docs/architecture/thumbnails.md).
//
//   - Before the first successful sentinel read the instance is unhealthy (503): it never proved it can serve.
//   - Within storeReadinessWindow of a successful read it is healthy, so one stalled read does not flip it.
//   - Past the window, a store that refuses this instance's reads (storeRefusedRead: denied credentials, wrong
//     bucket or prefix, missing sentinel) makes it unhealthy, because that is this instance's configuration and
//     another replica may be configured correctly.
//   - Past the window, a store that is only slow or unreachable (timeouts, transport errors, 5xx, throttling) makes
//     it degraded, which /ready still answers 200. Every replica reads the same object store, so failing them would
//     fail all of them in the same seconds and pull the whole pool out of rotation, including the cached objects
//     they can still serve; each uncached request reports the backend failure itself.
func (h *AssetHandler) StoreReadinessCheck() monitoring.HealthCheck {
	return func() monitoring.CheckResult {
		h.storeState.mu.Lock()
		lastSuccess, lastErr, refused := h.storeState.lastSuccess, h.storeState.lastErr, h.storeState.lastErrRefused
		h.storeState.mu.Unlock()
		if lastSuccess.IsZero() {
			msg := "readiness sentinel has not been read from the object store yet"
			if lastErr != nil {
				msg = fmt.Sprintf("readiness sentinel is not readable from the object store: %v", lastErr)
			}
			return monitoring.CheckResult{Status: monitoring.StatusUnhealthy, Message: msg}
		}
		age := h.clock().Sub(lastSuccess)
		if age > storeReadinessWindow {
			if refused {
				return monitoring.CheckResult{
					Status:  monitoring.StatusUnhealthy,
					Message: fmt.Sprintf("object store refuses the readiness sentinel read (last read %s ago): %v", age.Round(time.Second), lastErr),
				}
			}
			return monitoring.CheckResult{
				Status:  monitoring.StatusDegraded,
				Message: fmt.Sprintf("object store unavailable, serving cached objects only (sentinel last read %s ago): %v", age.Round(time.Second), lastErr),
			}
		}
		return monitoring.CheckResult{Status: monitoring.StatusHealthy}
	}
}

// RunStoreProbe reads the readiness sentinel immediately and then every storeProbeInterval until ctx ends, recording
// each outcome for StoreReadinessCheck.
func (h *AssetHandler) RunStoreProbe(ctx context.Context) {
	ticker := time.NewTicker(storeProbeInterval)
	defer ticker.Stop()
	for {
		h.recordStoreProbe(h.probeStore(ctx))
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// WithheldAssets reports the asset keys withheld from the public.
type WithheldAssets interface {
	Withheld(assetKey string) bool
}

// SetWithheld installs the withheld asset list. Nil withholds nothing.
func (h *AssetHandler) SetWithheld(withheld WithheldAssets) {
	h.withheld = withheld
}

// SetStoreProbeCounter wires the counter of sentinel probe outcomes, labelled by result.
func (h *AssetHandler) SetStoreProbeCounter(probes *prometheus.CounterVec) {
	h.storeProbes = probes
}

// recordStoreProbe stores one probe outcome and counts it. Failures that stay
// inside storeReadinessWindow do not change readiness and are only counted; the
// warning fires once when readiness lapses, and recovery is logged only after it.
func (h *AssetHandler) recordStoreProbe(err error) {
	h.storeState.mu.Lock()
	defer h.storeState.mu.Unlock()
	if err == nil {
		h.countStoreProbe("ok")
		if h.storeState.warned {
			h.logger.Info("Readiness sentinel readable from the object store again")
		}
		h.storeState.lastSuccess = h.clock()
		h.storeState.lastErr = nil
		h.storeState.failing = false
		h.storeState.warned = false
		return
	}
	refused := storeRefusedRead(err)
	if refused {
		h.countStoreProbe("refused")
	} else {
		h.countStoreProbe("unavailable")
	}
	h.storeState.lastErr = err
	h.storeState.lastErrRefused = refused
	h.storeState.failing = true
	lapsed := h.storeState.lastSuccess.IsZero() || h.clock().Sub(h.storeState.lastSuccess) > storeReadinessWindow
	if lapsed && !h.storeState.warned {
		h.storeState.warned = true
		h.logger.WithError(err).WithFields(logging.Fields{
			"bucket":  h.bucket,
			"refused": refused,
		}).Warn("Readiness sentinel unreadable from the object store for the whole readiness window")
	}
}

func (h *AssetHandler) countStoreProbe(result string) {
	if h.storeProbes != nil {
		h.storeProbes.WithLabelValues(result).Inc()
	}
}

// errEmptySentinel reports a sentinel object that exists but has no content.
var errEmptySentinel = errors.New("readiness sentinel is empty")

// errStoreNotConfigured reports an instance started without an object store client.
var errStoreNotConfigured = errors.New("object store client not configured")

// storeRefusedRead reports whether a sentinel probe failure is the store answering this instance with a refusal: a
// 4xx API error (AccessDenied, InvalidAccessKeyId, SignatureDoesNotMatch, NoSuchBucket, NoSuchKey), an empty
// sentinel, or no store client at all. Those come from this instance's credentials, bucket or prefix. Everything
// else (deadline exceeded, a transport error, a body cut off mid-read, a 5xx, throttling or request timeout) is the
// store being slow or unreachable, which every replica sharing it sees at once.
func storeRefusedRead(err error) bool {
	if errors.Is(err, errEmptySentinel) || errors.Is(err, errStoreNotConfigured) {
		return true
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "SlowDown", "Throttling", "ThrottlingException", "RequestTimeout", "RequestTimeTooSkewed", "ServiceUnavailable", "InternalError":
		return false
	}
	var respErr interface{ HTTPStatusCode() int }
	if errors.As(err, &respErr) {
		code := respErr.HTTPStatusCode()
		return code >= 400 && code < 500 && code != http.StatusTooManyRequests && code != http.StatusRequestTimeout
	}
	return apiErr.ErrorFault() == smithy.FaultClient
}

func (h *AssetHandler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// probeStore does a bounded GetObject of the readiness sentinel (mediakeys.ReadinessSentinelKey, written by
// Foghorn) and FULLY READS its body: readiness requires the whole tiny object to arrive, so a mid-body transport
// failure — not just a successful response header — is caught. Any failure (sentinel absent, AccessDenied, wrong
// bucket/endpoint, bad credentials, a truncated/failed body read, empty body) is returned as an error. The test seam
// storeProbeFn overrides it.
func (h *AssetHandler) probeStore(ctx context.Context) error {
	if h.storeProbeFn != nil {
		return h.storeProbeFn(ctx)
	}
	if h.s3 == nil {
		return errStoreNotConfigured
	}
	probeCtx, cancel := context.WithTimeout(ctx, storeProbeTimeout)
	defer cancel()
	out, err := h.s3.GetObject(probeCtx, &s3.GetObjectInput{
		Bucket: aws.String(h.bucket),
		Key:    aws.String(h.fullKey(mediakeys.ReadinessSentinelKey)),
	})
	if err != nil {
		return fmt.Errorf("get readiness sentinel: %w", err)
	}
	defer out.Body.Close() //nolint:errcheck
	// Read the whole (tiny) object, bounded, so a stream that fails mid-body cannot report ready. A non-empty read is
	// the proof; the exact content is not asserted (Foghorn owns it).
	data, rErr := io.ReadAll(io.LimitReader(out.Body, 256))
	switch {
	case rErr != nil:
		return fmt.Errorf("read readiness sentinel body: %w", rErr)
	case len(data) == 0:
		return errEmptySentinel
	}
	return nil
}

// isNotFoundS3Error reports whether err is the object-store's AUTHORITATIVE "no such object" (typed NoSuchKey/NotFound,
// or an APIError whose code says so). Everything else — a timeout, credential failure, throttle, wrong endpoint, or
// outage — is NOT proof of absence and must be treated as a backend failure, never a 404.
func isNotFoundS3Error(err error) bool {
	var noKey *s3types.NoSuchKey
	var notFound *s3types.NotFound
	if errors.As(err, &noKey) || errors.As(err, &notFound) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

func (h *AssetHandler) handleAssetOptions(c *gin.Context) {
	setAssetCORSHeaders(c)
	c.Status(http.StatusNoContent)
}

type invalidateCacheRequest struct {
	AssetKey string   `json:"assetKey"`
	Files    []string `json:"files"`
}

// handleGetAsset serves /assets/{assetKey}/{file} — Chandler's public contract. It maps the path DETERMINISTICALLY to
// the thumbnails key `thumbnails/{assetKey}/{file}` and serves it, with NO version resolution and NO Foghorn call.
func (h *AssetHandler) handleGetAsset(c *gin.Context) {
	setAssetCORSHeaders(c)
	assetKey := c.Param("assetKey")
	file := c.Param("file")

	policy, ok := allowedFiles[file]
	if !ok {
		c.Status(http.StatusNotFound)
		return
	}

	if h.bucket == "" {
		c.Status(http.StatusServiceUnavailable)
		return
	}

	// Reject path traversal
	if strings.Contains(assetKey, "/") || strings.Contains(assetKey, "..") {
		c.Status(http.StatusBadRequest)
		return
	}

	// A withheld asset answers as absent unless the request carries an
	// operator view grant, and an operator's copy is never stored by a cache.
	if h.withheld != nil && h.withheld.Withheld(assetKey) {
		if !assetview.Verify([]string{h.serviceToken, h.serviceTokenAccepted}, assetKey, c.Query(assetview.QueryParam), h.clock()) {
			c.Header("Cache-Control", "no-store")
			c.Status(http.StatusNotFound)
			return
		}
		policy.cacheControl = "private, no-store"
	}

	h.serveObjectKey(c, h.fullKey(path.Join("thumbnails", assetKey, file)), policy)
}

// serveObjectKey serves one exact S3 object (cache-or-fetch) under the given policy. It performs NO version
// resolution and NO Foghorn call — the caller supplies the resolved key. It is key-generic, not thumbnails-specific.
func (h *AssetHandler) serveObjectKey(c *gin.Context, s3Key string, policy assetPolicy) {
	if data, ct, hit := h.cache.GetFresh(s3Key, policy.cacheMaxAge); hit {
		h.cacheHits.Inc()
		c.Header("Cache-Control", policy.cacheControl)
		c.Data(http.StatusOK, ct, data)
		return
	}
	h.cacheMisses.Inc()

	out, err := h.s3.GetObject(c.Request.Context(), &s3.GetObjectInput{
		Bucket: aws.String(h.bucket),
		Key:    aws.String(s3Key),
	})
	if err != nil {
		h.s3Errors.Inc()
		// Distinguish "object absent" (404) from "backend cannot serve" (503). A typed NoSuchKey/NotFound is the
		// object genuinely not existing; a timeout, credential failure, throttle, or outage is NOT proof of absence
		// and must not be cached-as-missing or reported as 404 (which a CDN would cache).
		if isNotFoundS3Error(err) {
			h.logger.WithError(err).WithField("key", s3Key).Debug("S3 object not found")
			c.Status(http.StatusNotFound)
		} else {
			h.logger.WithError(err).WithField("key", s3Key).Warn("S3 backend failure serving object")
			c.Status(http.StatusServiceUnavailable)
		}
		return
	}
	defer out.Body.Close()

	data, err := io.ReadAll(out.Body)
	if err != nil {
		h.s3Errors.Inc()
		// A mid-stream body read failure is a backend/transport fault (the object exists — GetObject already
		// succeeded), not a bug in this handler: report 503 like the GetObject failure above, never 500.
		h.logger.WithError(err).WithField("key", s3Key).Warn("Failed to read S3 object body")
		c.Status(http.StatusServiceUnavailable)
		return
	}

	h.cache.Put(s3Key, data, policy.contentType)

	c.Header("Cache-Control", policy.cacheControl)
	c.Data(http.StatusOK, policy.contentType, data)
}

func setAssetCORSHeaders(c *gin.Context) {
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	c.Header("Access-Control-Allow-Headers", "DNT,User-Agent,X-Requested-With,If-Modified-Since,Cache-Control,Content-Type,Range")
	c.Header("Access-Control-Expose-Headers", "Content-Length,Content-Range,Accept-Ranges")
}

func (h *AssetHandler) handleInvalidateCache(c *gin.Context) {
	var req invalidateCacheRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}

	assetKey := strings.TrimSpace(req.AssetKey)
	if assetKey == "" || strings.Contains(assetKey, "/") || strings.Contains(assetKey, "..") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid assetKey"})
		return
	}

	files := req.Files
	if len(files) == 0 {
		files = make([]string, 0, len(allowedFiles))
		for file := range allowedFiles {
			files = append(files, file)
		}
	}

	invalidated := 0
	for _, file := range files {
		file = strings.TrimSpace(file)
		if _, ok := allowedFiles[file]; !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid file"})
			return
		}
		// Evict the deterministic key so the next request re-pulls the freshly-published (or deleted) object from S3.
		if h.cache.Delete(h.fullKey(path.Join("thumbnails", assetKey, file))) {
			invalidated++
		}
	}

	c.JSON(http.StatusOK, gin.H{"invalidated": invalidated})
}

func (h *AssetHandler) fullKey(key string) string {
	if h.prefix == "" {
		return key
	}
	return strings.TrimSuffix(h.prefix, "/") + "/" + key
}
