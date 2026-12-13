package abuse

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// EvaluationInterval is how often the live streams are evaluated.
	EvaluationInterval = 30 * time.Second
	// contextTTL bounds how stale a stream's title and endpoints may be.
	contextTTL = 5 * time.Minute
	// tenantRetryAfter is how soon a failed tenant lookup is retried.
	tenantRetryAfter = time.Minute
	// contextBatch is the most streams one Commodore call names.
	contextBatch = 100
	passTimeout  = 20 * time.Second
)

// LiveStream is one live stream as Foghorn's state sees it, with its viewers
// summed across every node serving it.
type LiveStream struct {
	TenantID   string
	StreamID   string
	PlaybackID string
	StreamName string
	Viewers    int
}

// TenantDirectory answers when a tenant was created. Creation time never
// changes, so an answer is kept for the process lifetime.
type TenantDirectory interface {
	TenantCreatedAt(ctx context.Context, tenantID string) (time.Time, error)
}

// VerificationDirectory answers whether a tenant is verified. Until tenant
// verification exists every tenant is VerificationUnknown.
type VerificationDirectory interface {
	TenantVerification(ctx context.Context, tenantID string) Verification
}

// StreamContexts reads stream titles and endpoint hosts from Commodore.
type StreamContexts interface {
	GetStreamAbuseContexts(ctx context.Context, refs []*commodorepb.StreamAbuseContextRef) ([]*commodorepb.StreamAbuseContext, error)
}

// Metrics are the gauges and counters the evaluator and refusal hooks export.
type Metrics struct {
	// StreamViewers holds one series per flagged live stream; its value is the
	// stream's viewers. Streams that match nothing that alerts are absent.
	StreamViewers *prometheus.GaugeVec // tenant_id, stream_id, playback_id, rules, severity, evidence
	// EvaluationErrors counts dependency failures by source.
	EvaluationErrors *prometheus.CounterVec // source
	// PublishRefusals counts refused publishes from suspended accounts and
	// blocklisted publishers.
	PublishRefusals *prometheus.CounterVec // tenant_id, reason
}

type cachedContext struct {
	title     string
	playback  string
	endpoints []Endpoint
	fetched   time.Time
}

type cachedTenant struct {
	createdAt time.Time
	failedAt  time.Time
}

type viewerSample struct {
	at      time.Time
	viewers int
}

// Evaluator periodically applies the abuse rules to every live stream.
type Evaluator struct {
	Streams      func() []LiveStream
	Tenants      TenantDirectory
	Verification VerificationDirectory
	Contexts     StreamContexts
	Blocked      HostBlocked
	Metrics      *Metrics
	Logger       logging.Logger
	Now          func() time.Time

	mu       sync.Mutex
	contexts map[string]*cachedContext // tenant_id/stream_id
	tenants  map[string]*cachedTenant
	history  map[string][]viewerSample
	exported map[string][]string // label values of the series set last pass
}

// Run evaluates every EvaluationInterval until ctx ends.
func (e *Evaluator) Run(ctx context.Context) {
	ticker := time.NewTicker(EvaluationInterval)
	defer ticker.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, passTimeout)
		e.Pass(passCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *Evaluator) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func streamKey(tenantID, streamID string) string { return tenantID + "/" + streamID }

// Pass evaluates the live streams once and replaces the exported findings.
// It returns the findings of the pass keyed by tenant_id/stream_id.
func (e *Evaluator) Pass(ctx context.Context) map[string]Finding {
	now := e.now()
	var live []LiveStream
	if e.Streams != nil {
		for _, s := range e.Streams() {
			if strings.TrimSpace(s.TenantID) == "" || strings.TrimSpace(s.StreamID) == "" {
				continue
			}
			live = append(live, s)
		}
	}

	e.mu.Lock()
	if e.contexts == nil {
		e.contexts = make(map[string]*cachedContext)
		e.tenants = make(map[string]*cachedTenant)
		e.history = make(map[string][]viewerSample)
	}
	e.mu.Unlock()

	e.refreshContexts(ctx, live, now)

	findings := make(map[string]Finding, len(live))
	seen := make(map[string]bool, len(live))
	exported := make(map[string][]string)
	values := make(map[string]float64)
	for _, s := range live {
		key := streamKey(s.TenantID, s.StreamID)
		seen[key] = true
		in := StreamInput{
			Viewers:         s.Viewers,
			TenantCreatedAt: e.tenantCreatedAt(ctx, s.TenantID, now),
			StreamName:      s.StreamName,
			ViewerFloor:     e.observeViewers(key, s.Viewers, now),
		}
		if e.Verification != nil {
			in.Verification = e.Verification.TenantVerification(ctx, s.TenantID)
		}
		playback := s.PlaybackID
		e.mu.Lock()
		if c := e.contexts[key]; c != nil {
			in.Title, in.Endpoints = c.title, c.endpoints
			if playback == "" {
				playback = c.playback
			}
		}
		e.mu.Unlock()

		f := Evaluate(in, now, e.Blocked)
		if len(f.Rules) == 0 {
			continue
		}
		findings[key] = f
		if f.Severity != "" {
			labels := []string{s.TenantID, s.StreamID, playback, strings.Join(f.Rules, ","), f.Severity, f.Evidence}
			id := strings.Join(labels, "\x00")
			exported[id], values[id] = labels, float64(s.Viewers)
		}
	}
	e.export(exported, values)

	e.mu.Lock()
	for key := range e.history {
		if !seen[key] {
			delete(e.history, key)
		}
	}
	for key := range e.contexts {
		if !seen[key] {
			delete(e.contexts, key)
		}
	}
	e.mu.Unlock()
	return findings
}

// export sets this pass's series and deletes the ones it no longer has, so a
// scrape never sees a still-flagged stream missing.
func (e *Evaluator) export(exported map[string][]string, values map[string]float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Metrics != nil && e.Metrics.StreamViewers != nil {
		for id, labels := range exported {
			e.Metrics.StreamViewers.WithLabelValues(labels...).Set(values[id])
		}
		for id, labels := range e.exported {
			if _, still := exported[id]; !still {
				e.Metrics.StreamViewers.DeleteLabelValues(labels...)
			}
		}
	}
	e.exported = exported
}

// observeViewers records this pass's sample and returns the lowest earlier
// sample within ViewerSpikeWindow, or -1 when there is none.
func (e *Evaluator) observeViewers(key string, viewers int, now time.Time) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	floor := -1
	kept := e.history[key][:0]
	for _, sample := range e.history[key] {
		if now.Sub(sample.at) > ViewerSpikeWindow {
			continue
		}
		kept = append(kept, sample)
		if floor < 0 || sample.viewers < floor {
			floor = sample.viewers
		}
	}
	e.history[key] = append(kept, viewerSample{at: now, viewers: viewers})
	return floor
}

func (e *Evaluator) tenantCreatedAt(ctx context.Context, tenantID string, now time.Time) time.Time {
	e.mu.Lock()
	cached := e.tenants[tenantID]
	e.mu.Unlock()
	if cached != nil && (!cached.createdAt.IsZero() || now.Sub(cached.failedAt) < tenantRetryAfter) {
		return cached.createdAt
	}
	if e.Tenants == nil {
		return time.Time{}
	}
	createdAt, err := e.Tenants.TenantCreatedAt(ctx, tenantID)
	entry := &cachedTenant{createdAt: createdAt}
	if err != nil || createdAt.IsZero() {
		entry = &cachedTenant{failedAt: now}
		e.countError("quartermaster")
		if e.Logger != nil && err != nil {
			e.Logger.WithError(err).WithField("tenant_id", tenantID).Warn("Abuse evaluator could not read tenant age")
		}
	}
	e.mu.Lock()
	e.tenants[tenantID] = entry
	e.mu.Unlock()
	return entry.createdAt
}

// refreshContexts reads the titles and endpoints of streams whose cached
// context is missing or older than contextTTL. A failed read keeps the stale
// context and retries next pass.
func (e *Evaluator) refreshContexts(ctx context.Context, live []LiveStream, now time.Time) {
	if e.Contexts == nil {
		return
	}
	var refs []*commodorepb.StreamAbuseContextRef
	e.mu.Lock()
	for _, s := range live {
		if c := e.contexts[streamKey(s.TenantID, s.StreamID)]; c == nil || now.Sub(c.fetched) >= contextTTL {
			refs = append(refs, &commodorepb.StreamAbuseContextRef{TenantId: s.TenantID, StreamId: s.StreamID})
		}
	}
	e.mu.Unlock()
	for start := 0; start < len(refs); start += contextBatch {
		end := min(start+contextBatch, len(refs))
		batch := refs[start:end]
		got, err := e.Contexts.GetStreamAbuseContexts(ctx, batch)
		if err != nil {
			e.countError("commodore")
			if e.Logger != nil {
				e.Logger.WithError(err).WithField("streams", len(batch)).Warn("Abuse evaluator could not read stream contexts")
			}
			continue
		}
		e.mu.Lock()
		// A stream Commodore did not return (deleted, or another tenant's) is
		// cached empty so it is not asked for again every pass.
		for _, ref := range batch {
			e.contexts[streamKey(ref.GetTenantId(), ref.GetStreamId())] = &cachedContext{fetched: now}
		}
		for _, c := range got {
			entry := &cachedContext{title: c.GetTitle(), playback: c.GetPlaybackId(), fetched: now}
			for _, endpoint := range c.GetEndpoints() {
				if host := strings.TrimSpace(endpoint.GetHost()); host != "" {
					entry.endpoints = append(entry.endpoints, Endpoint{Kind: endpoint.GetKind(), Host: host})
				}
			}
			e.contexts[streamKey(c.GetTenantId(), c.GetStreamId())] = entry
		}
		e.mu.Unlock()
	}
}

func (e *Evaluator) countError(source string) {
	if e.Metrics != nil && e.Metrics.EvaluationErrors != nil {
		e.Metrics.EvaluationErrors.WithLabelValues(source).Inc()
	}
}
