package abuse

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

const (
	youngTenant = "11111111-1111-4111-8111-00000000000a"
	oldTenant   = "11111111-1111-4111-8111-00000000000b"
)

type fakeTenants map[string]time.Time

func (f fakeTenants) TenantCreatedAt(_ context.Context, id string) (time.Time, error) {
	if at, ok := f[id]; ok {
		return at, nil
	}
	return time.Time{}, errors.New("unknown tenant")
}

type fakeVerification map[string]Verification

func (f fakeVerification) TenantVerification(_ context.Context, id string) Verification { return f[id] }

type fakeContexts struct {
	byStream map[string]*commodorepb.StreamAbuseContext
	calls    int
}

func (f *fakeContexts) GetStreamAbuseContexts(_ context.Context, refs []*commodorepb.StreamAbuseContextRef) ([]*commodorepb.StreamAbuseContext, error) {
	f.calls++
	var out []*commodorepb.StreamAbuseContext
	for _, ref := range refs {
		if c, ok := f.byStream[ref.GetStreamId()]; ok && c.GetTenantId() == ref.GetTenantId() {
			out = append(out, c)
		}
	}
	return out, nil
}

func newTestMetrics() *Metrics {
	return &Metrics{
		StreamViewers:    prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "foghorn_abuse_stream_viewers"}, []string{"tenant_id", "stream_id", "playback_id", "rules", "severity", "evidence"}),
		EvaluationErrors: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "foghorn_abuse_evaluation_errors_total"}, []string{"source"}),
		PublishRefusals:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "foghorn_abuse_publish_refusals_total"}, []string{"tenant_id", "reason"}),
	}
}

type harness struct {
	now      time.Time
	streams  []LiveStream
	contexts *fakeContexts
	metrics  *Metrics
	eval     *Evaluator
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{now: time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC), contexts: &fakeContexts{byStream: map[string]*commodorepb.StreamAbuseContext{}}, metrics: newTestMetrics()}
	h.eval = &Evaluator{
		Streams: func() []LiveStream { return h.streams },
		Tenants: fakeTenants{
			youngTenant: h.now.Add(-3 * 24 * time.Hour),
			oldTenant:   h.now.Add(-400 * 24 * time.Hour),
		},
		Verification: UnknownVerification{},
		Contexts:     h.contexts,
		Metrics:      h.metrics,
		Now:          func() time.Time { return h.now },
	}
	return h
}

func (h *harness) stream(tenant, stream, title string, viewers int, hosts ...string) {
	h.streams = append(h.streams, LiveStream{TenantID: tenant, StreamID: stream, PlaybackID: "pb-" + stream, Viewers: viewers})
	c := &commodorepb.StreamAbuseContext{TenantId: tenant, StreamId: stream, Title: title, PlaybackId: "pb-" + stream}
	for _, host := range hosts {
		c.Endpoints = append(c.Endpoints, &commodorepb.TenantEndpoint{Kind: "push_target", Host: host})
	}
	h.contexts.byStream[stream] = c
}

func (h *harness) exported(stream string) (rules, severity string, viewers float64, ok bool) {
	ch := make(chan prometheus.Metric, 64)
	h.metrics.StreamViewers.Collect(ch)
	close(ch)
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			continue
		}
		labels := map[string]string{}
		for _, l := range pb.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["stream_id"] == stream {
			return labels["rules"], labels["severity"], pb.GetGauge().GetValue(), true
		}
	}
	return "", "", 0, false
}

func TestEvaluatorFlagsEachRule(t *testing.T) {
	h := newHarness(t)
	h.stream(youngTenant, "a-only", "Morning yoga", 40)                               // (a)
	h.stream(oldTenant, "b-only", "Studio feed", 3, "line.xtream-panel.example:8080") // (b)
	h.stream(oldTenant, "c-only", "beIN Sports 1 HD", 900)                            // (c) alone, old account
	h.stream(youngTenant, "a-and-c", "beIN Sports 1 HD", 120)                         // (a)+(c)
	h.stream(youngTenant, "a-and-b", "Channel 4", 60, "RELAY.IPTV-CDN.example")       // (a)+(b)
	h.stream(oldTenant, "quiet", "Weekly standup", 900)                               // nothing
	h.stream(youngTenant, "small", "beIN Sports 1 HD", 5)                             // (c) alone, under the audience limit
	h.eval.Pass(context.Background())

	for _, tc := range []struct {
		stream, rules, severity string
	}{
		{"a-only", "young_account_audience", SeverityWarning},
		{"b-only", "restream_host", SeverityWarning},
		{"a-and-c", "title_keywords,young_account_audience", SeverityCritical},
		{"a-and-b", "restream_host,young_account_audience", SeverityCritical},
	} {
		rules, severity, _, ok := h.exported(tc.stream)
		if !ok || rules != tc.rules || severity != tc.severity {
			t.Errorf("%s exported rules=%q severity=%q ok=%v, want %q %q", tc.stream, rules, severity, ok, tc.rules, tc.severity)
		}
	}
	for _, stream := range []string{"c-only", "quiet", "small"} {
		if rules, _, _, ok := h.exported(stream); ok {
			t.Errorf("%s exported rules=%q, want no series", stream, rules)
		}
	}
	// (c) still matches on its own; it only does not alert.
	if f := h.eval.Pass(context.Background())[youngTenant+"/small"]; !slices.Equal(f.Rules, []string{RuleTitleKeywords}) || f.Severity != "" {
		t.Errorf("keyword-only finding = %+v", f)
	}
}

func TestEvaluatorFlagsViewerSpikeOnYoungAccount(t *testing.T) {
	h := newHarness(t)
	h.stream(youngTenant, "spike", "Untitled", 10)
	h.stream(oldTenant, "old-spike", "Untitled", 10)
	h.eval.Pass(context.Background())

	h.now = h.now.Add(4 * time.Minute)
	h.streams[0].Viewers, h.streams[1].Viewers = 20, 400
	h.eval.Pass(context.Background())
	if _, _, _, ok := h.exported("spike"); ok {
		t.Fatal("20 viewers flagged before any spike")
	}

	h.now = h.now.Add(4 * time.Minute)
	h.streams[0].Viewers, h.streams[1].Viewers = 70, 900
	h.eval.Pass(context.Background())
	rules, severity, viewers, ok := h.exported("spike")
	if !ok || !strings.Contains(rules, RuleViewerSpike) || severity != SeverityCritical || viewers != 70 {
		t.Fatalf("spike exported rules=%q severity=%q viewers=%v ok=%v", rules, severity, viewers, ok)
	}
	if _, _, _, ok := h.exported("old-spike"); ok {
		t.Fatal("an old account's growth must not be flagged")
	}

	// The 10-viewer sample left the window: 70 against a floor of 20 is +50.
	h.now = h.now.Add(3 * time.Minute)
	h.eval.Pass(context.Background())
	if rules, _, _, _ := h.exported("spike"); !strings.Contains(rules, RuleViewerSpike) {
		t.Fatalf("spike against the remaining floor not flagged: %q", rules)
	}
	// Once the floor itself is within 50 of the audience, only (a) remains.
	h.now = h.now.Add(9 * time.Minute)
	h.eval.Pass(context.Background())
	if rules, severity, _, _ := h.exported("spike"); rules != RuleYoungAccountAudience || severity != SeverityWarning {
		t.Fatalf("after the window rules=%q severity=%q", rules, severity)
	}
}

func TestEvaluatorFirstSightingIsNotASpike(t *testing.T) {
	h := newHarness(t)
	h.stream(youngTenant, "fresh", "Untitled", 300)
	h.eval.Pass(context.Background())
	if rules, _, _, _ := h.exported("fresh"); strings.Contains(rules, RuleViewerSpike) {
		t.Fatalf("a stream seen once has no earlier sample to spike from: %q", rules)
	}
}

func TestEvaluatorTreatsUnverifiedTenantAsYoung(t *testing.T) {
	h := newHarness(t)
	h.eval.Verification = fakeVerification{oldTenant: VerificationUnverified}
	h.stream(oldTenant, "unverified", "Untitled", 30)
	h.eval.Pass(context.Background())
	if rules, _, _, ok := h.exported("unverified"); !ok || rules != RuleYoungAccountAudience {
		t.Fatalf("unverified tenant rules=%q ok=%v", rules, ok)
	}
}

func TestEvaluatorDropsEndedStreamsAndCachesContexts(t *testing.T) {
	h := newHarness(t)
	h.stream(youngTenant, "gone", "Untitled", 40)
	h.eval.Pass(context.Background())
	if _, _, _, ok := h.exported("gone"); !ok {
		t.Fatal("expected a series while live")
	}
	h.eval.Pass(context.Background())
	if h.contexts.calls != 1 {
		t.Fatalf("Commodore read %d times within the context TTL, want 1", h.contexts.calls)
	}
	h.streams = nil
	h.eval.Pass(context.Background())
	if _, _, _, ok := h.exported("gone"); ok {
		t.Fatal("an ended stream's series must be removed")
	}
}

func TestEvaluatorSkipsTenantWithUnknownAge(t *testing.T) {
	h := newHarness(t)
	h.stream("11111111-1111-4111-8111-0000000000ff", "unknown", "Untitled", 500)
	h.eval.Pass(context.Background())
	if _, _, _, ok := h.exported("unknown"); ok {
		t.Fatal("a tenant whose age is unknown must not be flagged as young")
	}
	if got := testutil.ToFloat64(h.metrics.EvaluationErrors.WithLabelValues("quartermaster")); got != 1 {
		t.Fatalf("quartermaster errors = %v, want 1", got)
	}
}

func TestEvaluatorUsesBlocklist(t *testing.T) {
	h := newHarness(t)
	h.eval.Blocked = func(host string) bool { return host == "pirate-relay.example" }
	h.stream(oldTenant, "blocked", "Studio", 1, "pirate-relay.example")
	h.eval.Pass(context.Background())
	if rules, _, _, ok := h.exported("blocked"); !ok || rules != RuleRestreamHost {
		t.Fatalf("blocklisted host rules=%q ok=%v", rules, ok)
	}
}

func TestRecordPublishRefusalCountsAbuseReasonsOnly(t *testing.T) {
	m := newTestMetrics()
	SetRefusalMetrics(m)
	t.Cleanup(func() { SetRefusalMetrics(nil) })
	RecordPublishRefusal("account_suspended", youngTenant)
	RecordPublishRefusal("account_suspended", youngTenant)
	RecordPublishRefusal("publisher_blocked", "")
	RecordBlocklistRefusal(oldTenant)
	RecordPublishRefusal("invalid_stream_key", "")
	RecordPublishRefusal("duplicate_ingest", youngTenant)

	if got := testutil.ToFloat64(m.PublishRefusals.WithLabelValues(youngTenant, "account_suspended")); got != 2 {
		t.Fatalf("account_suspended = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.PublishRefusals.WithLabelValues("", "publisher_blocked")); got != 1 {
		t.Fatalf("publisher_blocked = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.PublishRefusals.WithLabelValues(oldTenant, ReasonBlocklistedTarget)); got != 1 {
		t.Fatalf("blocklisted_target = %v, want 1", got)
	}
	if got := testutil.CollectAndCount(m.PublishRefusals); got != 3 {
		t.Fatalf("refusal series = %d, want 3 (other reasons are not abuse signals)", got)
	}
}
