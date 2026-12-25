package triggers

import (
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/ingesterrors"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/pushstatusoutbox"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklistcache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// abuseRefusals installs fresh abuse refusal counters for one test.
func abuseRefusals(t *testing.T) *prometheus.CounterVec {
	t.Helper()
	refusals := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_abuse_publish_refusals_total"}, []string{"tenant_id", "reason"})
	abuse.SetRefusalMetrics(&abuse.Metrics{PublishRefusals: refusals})
	t.Cleanup(func() { abuse.SetRefusalMetrics(nil) })
	return refusals
}

func blocklistWith(t *testing.T, entries ...blocklist.Entry) *blocklistcache.Cache {
	t.Helper()
	cache := blocklistcache.New(func() blocklistcache.Source { return nil }, nil)
	cache.Store(blocklist.NewSnapshot(entries))
	return cache
}

// A publish from a blocked network is refused before its stream key is
// resolved, and the refusal is counted with reason "blocked_network" and no tenant.
func TestPublishFromBlockedNetworkIsRefusedAndCounted(t *testing.T) {
	identity := &commodorepb.ValidateStreamKeyResponse{
		Valid: true, TenantId: "5eed0005-7a11-4e5e-8001-5eed0000000a", UserId: "user-1", StreamId: "stream-1", InternalName: "internal-1",
	}
	commodoreClient, cleanup, _ := setupCommodoreClientWithStub(t, identity, nil)
	t.Cleanup(cleanup)
	p := newTestProcessor(t)
	p.commodoreClient = commodoreClient
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.PublisherCIDR, Value: "203.0.113.0/24"}))
	sink := &capturedServiceEvents{}
	p.ingestRefusals = newIngestRefusalRecorder(sink.send, "foghorn-1", p.logger)
	refusals := abuseRefusals(t)
	logs := &bytes.Buffer{}
	p.logger.SetOutput(logs)

	_, abort, err := p.handlePushRewrite(pushRewriteFrom("blocked-attempt", "sk-pirate", "203.0.113.50", "RTMP"))
	if err == nil || !abort {
		t.Fatalf("blocked network publish: abort=%v err=%v, want refused", abort, err)
	}
	if got := logs.String(); !strings.Contains(got, "connector=rtmp") || !strings.Contains(got, logging.RedactSecret("sk-pirate")) || strings.Contains(got, "sk-pirate") {
		t.Fatalf("the refusal log needs the connector and a tag of the key, never the key: %s", got)
	}
	ingestErr, ok := errors.AsType[*ingesterrors.IngestError](err)
	if !ok || ingestErr.Code != ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED {
		t.Fatalf("refusal = %v, want INGEST_ERROR_BLOCKED", err)
	}
	if retry, explicit := ingestErr.RetryableOverride(); !explicit || retry {
		t.Fatalf("blocked refusal retry=%v explicit=%v, want terminal", retry, explicit)
	}
	p.ingestRefusals.flush()
	if len(sink.events) != 1 {
		t.Fatalf("sent %d batches, want 1", len(sink.events))
	}
	aggs := sink.events[0].GetIngestRefusalBatch().GetAggregates()
	if len(aggs) != 1 || aggs[0].GetReason() != "blocked_network" || aggs[0].GetTenantId() != "" || aggs[0].GetIpPrefix() != "203.0.113.0/24" {
		t.Fatalf("aggregates = %v, want one untenanted blocked_network refusal", aggs)
	}
	// The AbuseBlocklistRefusal alert counts reasons that contain "block".
	if !abuse.IsAbuseRefusal(aggs[0].GetReason()) {
		t.Fatalf("refusal reason %q is not an abuse refusal", aggs[0].GetReason())
	}
	if got := testutil.ToFloat64(refusals.WithLabelValues("", "blocked_network")); got != 1 {
		t.Fatalf("abuse publish refusals = %v, want 1 untenanted blocked_network refusal", got)
	}
}

func TestStreamBlockedRejectionMapsToBlockedIngestError(t *testing.T) {
	if got := ingestErrorCodeForStreamKeyRejection(commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED); got != ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED {
		t.Fatalf("STREAM_BLOCKED maps to %v", got)
	}
	// The refusal reason tells a blocked stream from a blocked network, which
	// share the public error code.
	reason := ingestRefusalReason(ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED, "blocked"))
	if reason != "blocked_stream" || !abuse.IsAbuseRefusal(reason) {
		t.Fatalf("blocked stream refusal reason = %q, want blocked_stream counted as an abuse refusal", reason)
	}
}

// A push target whose host is blocked is dropped from the activation and
// marked failed with reason blocked_destination; other targets stay.
func TestRetireBlockedPushTargetsDropsBlockedHosts(t *testing.T) {
	testRetireBlockedPushTarget(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "pirate-cdn.example"}, "rtmp://ingest.pirate-cdn.example/live/key")
}

// A blocked address is also refused behind a host name that is not blocked.
func TestRetireBlockedPushTargetsDropsNamesOfBlockedAddresses(t *testing.T) {
	testRetireBlockedPushTarget(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "127.0.0.1"}, "rtmp://localhost/live/key")
}

func testRetireBlockedPushTarget(t *testing.T, entry blocklist.Entry, blockedURI string) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	previousDB := control.GetDB()
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(previousDB) })
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO foghorn.push_target_status_outbox")).
		WithArgs("blocked", "tenant-1", "failed", pushstatusoutbox.ReasonBlockedDestination, sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	p := newTestProcessor(t)
	p.SetBlocklist(blocklistWith(t, entry))
	activation := &ipcpb.ActivatePushTargets{StreamName: "live+internal-1", Targets: []*ipcpb.PushTargetSpec{
		{TargetId: "blocked", TargetUri: blockedURI},
		{TargetId: "allowed", TargetUri: "rtmp://198.51.100.8/app/key"},
	}}
	refusals := abuseRefusals(t)
	_ = p.retireBlockedPushTargets(t.Context(), control.AdmissionEffect{TenantID: "tenant-1", NodeID: "edge-node-1"}, activation)
	if len(activation.GetTargets()) != 1 || activation.GetTargets()[0].GetTargetId() != "allowed" {
		t.Fatalf("targets = %v, want only the allowed target", activation.GetTargets())
	}
	if got := testutil.ToFloat64(refusals.WithLabelValues("tenant-1", abuse.ReasonBlocklistedTarget)); got != 1 {
		t.Fatalf("blocklisted target refusals = %v, want 1 for the tenant", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A pull source whose host is blocked is not placed, so no node dials it.
func TestPullFromBlockedSourceHostIsNotPlaced(t *testing.T) {
	p := newTestProcessor(t)
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "pirate-cdn.example"}))
	resp := &commodorepb.ResolvePullSourceByInternalNameResponse{SourceUri: "https://pirate-cdn.example/match.m3u8", TenantId: "tenant-1", StreamId: "stream-1"}
	refusals := abuseRefusals(t)
	source, abort, err := p.placeResolvedPullSource(t.Context(), "pull+internal-1", "internal-1", &ipcpb.MistTrigger{NodeId: "edge-node-1"}, resp, localauthority.SourceSnapshot{}, false)
	if err != nil || abort || source != control.OfflineNotPlaced {
		t.Fatalf("blocked pull = %q abort=%v err=%v, want %q", source, abort, err, control.OfflineNotPlaced)
	}
	if got := testutil.ToFloat64(refusals.WithLabelValues("tenant-1", abuse.ReasonBlocklistedTarget)); got != 1 {
		t.Fatalf("blocklisted source refusals = %v, want 1 for the tenant", got)
	}
}

// The abuse evaluator's Blocked lookup is the platform blocklist's target
// hosts, so a blocklisted restream destination flags the stream even when no
// seed pattern names it.
func TestBlocklistedTargetHostFlagsAbuseEvaluation(t *testing.T) {
	cache := blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "pirate-cdn.example"})
	input := abuse.StreamInput{ViewerFloor: -1, Endpoints: []abuse.Endpoint{{Kind: "push_target", Host: "ingest.pirate-cdn.example"}}}
	if finding := abuse.Evaluate(input, time.Now(), cache.BlockedHost); !slices.Contains(finding.Rules, abuse.RuleRestreamHost) {
		t.Fatalf("finding = %+v, want the restream host rule for a blocklisted host", finding)
	}
	input.Endpoints[0].Host = "notpirate-cdn.example"
	if finding := abuse.Evaluate(input, time.Now(), cache.BlockedHost); slices.Contains(finding.Rules, abuse.RuleRestreamHost) {
		t.Fatalf("finding = %+v, an unrelated host matched", finding)
	}
}

// A playback-auth webhook on a blocked host is not called, also by the
// evaluators that have no Processor of their own.
func TestPlaybackWebhookOnBlockedHostIsNotCalled(t *testing.T) {
	previous := playbackWebhookBlockedHost.Load()
	t.Cleanup(func() { playbackWebhookBlockedHost.Store(previous) })
	SetPlaybackWebhookBlockedHost(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.TargetHost, Value: "blocked.invalid"}).RefusedHost)
	for host, want := range map[string]string{
		"hooks.Blocked.invalid": "refused by the destination policy: destination host is not allowed on this platform",
		"allowed.invalid":       "the host name could not be resolved",
	} {
		policy := &commodorepb.ResolvePlaybackPolicyResponse{Type: "webhook", WebhookPolicy: &commodorepb.PlaybackWebhookPolicy{Url: "https://" + host + "/access", SecretPt: "secret", TimeoutMs: 1000}}
		d := EvaluatePlaybackPolicyDetailed(t.Context(), logging.NewLogger(), "stream", webhookUserAgentViewer(nil), policy, nil)
		if d.Allowed || d.Detail != want {
			t.Errorf("%s: decision = %+v, want detail %q", host, d, want)
		}
	}
}
