package handlers

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/leases"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/gin-gonic/gin"
)

// triggerTestNodeID is the node the trigger tests run as and seed for.
const triggerTestNodeID = "edge-trigger-test"

// triggerSeedVersion numbers the seeds the package's tests apply. The config
// manager is process-wide and refuses a seed older than the one it holds, so
// every applied seed takes the next version.
var triggerSeedVersion atomic.Uint64

// applyTriggerSeed applies seed as the next seed version for the test node.
func applyTriggerSeed(seed *ipcpb.ConfigSeed) {
	seed.NodeId = triggerTestNodeID
	seed.SeedVersion = triggerSeedVersion.Add(1)
	config.ApplySeed(seed, nil)
}

// setupTriggerTest applies a node-owner seed to the package's manager, with
// durable state in a per-test directory.
func setupTriggerTest(t *testing.T, tenantID string) {
	t.Helper()
	appconfigtest.Setenv(t, "NODE_ID", triggerTestNodeID)
	appconfigtest.Setenv(t, "HELMSMAN_STATE_DIR", t.TempDir())
	isolateProcessingOverrideState(t)
	gin.SetMode(gin.TestMode)
	logger = logging.NewLoggerWithService("handlers-test")
	metrics = nil
	config.InitManager(logger)
	applyTriggerSeed(&ipcpb.ConfigSeed{TenantId: tenantID})
}

func newWebhookContext(body string) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(body))
	// Mist stamps its trigger identity headers on every trigger; PUSH_INPUT_CLOSE now
	// requires X-Trigger-UUID (fail-closed on a malformed/non-Mist close), so seed it here.
	req.Header.Set("X-Trigger-UUID", "test-trigger-uuid")
	ctx.Request = req
	return ctx, recorder
}

func TestMistTriggerForwardContextDetachesOnlyNonBlockingTriggers(t *testing.T) {
	requestContext, cancel := context.WithCancel(context.Background())
	cancel()

	nonBlocking := mistTriggerForwardContext(requestContext, &ipcpb.MistTrigger{})
	if err := nonBlocking.Err(); err != nil {
		t.Fatalf("non-blocking trigger inherited request cancellation: %v", err)
	}
	blocking := mistTriggerForwardContext(requestContext, &ipcpb.MistTrigger{Blocking: true})
	if !errors.Is(blocking.Err(), context.Canceled) {
		t.Fatalf("blocking trigger lost request cancellation: %v", blocking.Err())
	}
}

func stubSendMistTrigger(t *testing.T, fn func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error)) {
	t.Helper()
	originalSend, originalAdmit := sendMistTrigger, admitPublisher
	originalDurable := sendDurableMistTrigger
	sendMistTrigger = func(_ context.Context, trigger *ipcpb.MistTrigger, _ logging.Logger) (*control.MistTriggerResult, error) {
		return fn(trigger)
	}
	admitPublisher = sendMistTrigger
	sendDurableMistTrigger = func(trigger *ipcpb.MistTrigger) error {
		_, err := fn(trigger)
		return err
	}
	originalBilling := recordProcessBillingSample
	recordProcessBillingSample = func(_ string, trigger *ipcpb.MistTrigger) (string, error) {
		_, err := fn(trigger)
		return trigger.GetRequestId(), err
	}
	t.Cleanup(func() {
		sendMistTrigger, admitPublisher = originalSend, originalAdmit
		sendDurableMistTrigger = originalDurable
		recordProcessBillingSample = originalBilling
	})
}

func TestForwardDurableRejectsUnregisteredTriggerType(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	called := false
	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		called = true
		return &control.MistTriggerResult{}, nil
	})

	_, err := forwardDurable(string(mist.TriggerThumbnailUpdated), []byte("payload"), &ipcpb.MistTrigger{
		TriggerType: string(mist.TriggerThumbnailUpdated),
	})
	if err == nil {
		t.Fatal("expected unregistered durable trigger to fail")
	}
	if !strings.Contains(err.Error(), "not registered durable") {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Fatal("unregistered durable trigger reached WAL sender")
	}
}

func TestForwardDurableAcceptsRegisteredTriggerTypes(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	var sent *ipcpb.MistTrigger
	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		sent = trigger
		return &control.MistTriggerResult{}, nil
	})

	durableTypes := []mist.TriggerType{
		mist.TriggerUserEnd,
		mist.TriggerStreamEnd,
		mist.TriggerPushEnd,
		mist.TriggerPushInputClose,
		mist.TriggerRecordingEnd,
		mist.TriggerRecordingSegment,
		mist.TriggerLivepeerSegmentComplete,
		mist.TriggerProcessAVSegmentComplete,
	}
	for _, triggerType := range durableTypes {
		triggerType := triggerType
		t.Run(string(triggerType), func(t *testing.T) {
			sent = nil
			trigger := &ipcpb.MistTrigger{TriggerType: string(triggerType)}
			sourceEventID, err := forwardDurable(string(triggerType), []byte("payload:"+string(triggerType)), trigger)
			if err != nil {
				t.Fatalf("forwardDurable: %v", err)
			}
			if sourceEventID == "" {
				t.Fatal("source_event_id is empty")
			}
			if sent == nil {
				t.Fatal("expected WAL sender call")
			}
			if sent.GetRequestId() != sourceEventID {
				t.Fatalf("request_id = %q, want %q", sent.GetRequestId(), sourceEventID)
			}
			if sent.GetEventId() == "" {
				t.Fatal("event_id is empty")
			}
		})
	}
}

func TestTriggerHandlersLeaveResourceTenantUnasserted(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	tests := []struct {
		name     string
		body     string
		handler  func(*gin.Context)
		response string
		raw      bool
	}{
		{
			name:     "push_rewrite",
			body:     "rtmp://ingest/app\nexample.com\nstream-key",
			handler:  HandlePushRewrite,
			response: "allow",
		},
		{
			name:     "play_rewrite",
			body:     "stream-name\n192.0.2.10\nHLS\nhttp://example.com/view",
			handler:  HandlePlayRewrite,
			response: "resolve",
		},
		{
			name:     "user_new",
			body:     "vod+abc123\n192.0.2.20\nconn-1\nHLS\nhttp://example.com/view\nsess-1",
			handler:  HandleUserNew,
			response: "true",
		},
		{
			name:     "user_end",
			body:     "sess-1\nvod+abc123\nHLS\n192.0.2.20\n10\n20\n30\ntag-a",
			handler:  HandleUserEnd,
			response: "OK",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			var got *ipcpb.MistTrigger
			stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
				got = trigger
				if test.name == "user_end" {
					return &control.MistTriggerResult{}, nil
				}
				return &control.MistTriggerResult{Response: test.response}, nil
			})

			ctx, recorder := newWebhookContext(test.body)
			test.handler(ctx)

			if recorder.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d", recorder.Code)
			}
			if test.name != "user_end" && recorder.Body.String() != test.response {
				t.Fatalf("expected response %q, got %q", test.response, recorder.Body.String())
			}
			if test.name == "user_end" && recorder.Body.String() != "OK" {
				t.Fatalf("expected response %q, got %q", "OK", recorder.Body.String())
			}
			if got == nil {
				t.Fatalf("expected mist trigger to be sent")
			}
			if got.TenantId != nil {
				t.Fatalf("node owner asserted as resource tenant: %q", got.GetTenantId())
			}
		})
	}
}

func TestHandleStreamSourceUsesDVRSourceOverride(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")
	control.RegisterDVRSourceOverride("live+stream-1", "dtsc://9.9.9.9:4200/live+stream-1", "recording")
	t.Cleanup(func() { control.ClearDVRSourceOverride("live+stream-1") })

	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		t.Fatalf("DVR source override should be resolved locally, forwarded trigger: %+v", trigger)
		return nil, nil
	})

	ctx, recorder := newWebhookContext("live+stream-1")
	HandleStreamSource(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}
	if got := recorder.Body.String(); got != "dtsc://9.9.9.9:4200/live+stream-1" {
		t.Fatalf("expected DVR source override response, got %q", got)
	}
}

// Without a decision from Foghorn, as for sources that an older Helmsman
// stored, Mist may only read a recording's source from a public address.
func TestHandleStreamSourceKeepsDVRSourcePublic(t *testing.T) {
	for source, want := range map[string]string{
		"dtsc://10.1.2.3:4200/live+stream-1":          "offline:unavailable",
		"dtsc://127.0.0.1:4200/live+stream-1":         "offline:unavailable",
		"dtsc://[::ffff:10.1.2.3]:4200/live+stream-1": "offline:unavailable",
		"dtsc://$host:4200/live+stream-1":             "offline:unavailable",
		"dtsc://9.9.9.9:4200/live+stream-1":           "dtsc://9.9.9.9:4200/live+stream-1",
	} {
		t.Run(source, func(t *testing.T) {
			setupTriggerTest(t, "tenant-39b")
			control.RegisterDVRSourceOverride("live+stream-1", source, "recording")
			t.Cleanup(func() { control.ClearDVRSourceOverride("live+stream-1") })
			ctx, recorder := newWebhookContext("live+stream-1")
			HandleStreamSource(ctx)
			if got := recorder.Body.String(); got != want {
				t.Fatalf("source = %q, want %q", got, want)
			}
		})
	}
}

func TestHandleStreamSourceUsesLocalSourceOverride(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")
	setProcessingSourceOverride("vod+clip-runtime", "/var/lib/frameworks/edge-storage/clips/stream/hash.mkv")
	t.Cleanup(func() { clearProcessingSourceOverride("vod+clip-runtime") })

	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		t.Fatalf("local source override should be resolved locally, forwarded trigger: %+v", trigger)
		return nil, nil
	})

	ctx, recorder := newWebhookContext("vod+clip-runtime")
	HandleStreamSource(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}
	if got := recorder.Body.String(); got != "/var/lib/frameworks/edge-storage/clips/stream/hash.mkv" {
		t.Fatalf("expected local source override response, got %q", got)
	}
}

// A local source override hands Mist a file it keeps open, so the stream must
// hold a resolved source lease on that file and its sidecars, as a
// Foghorn-resolved local or relay source does.
func TestHandleStreamSourceLocalOverrideHoldsResolvedLease(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")
	tracker := installTestTracker(t)
	const streamName = "vod+override-lease-int"
	output := filepath.Join(t.TempDir(), "override.mkv")
	setProcessingSourceOverride(streamName, output)
	t.Cleanup(func() { clearProcessingSourceOverride(streamName) })

	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		t.Fatalf("local source override should be resolved locally, forwarded trigger: %+v", trigger)
		return nil, nil
	})

	ctx, recorder := newWebhookContext(streamName)
	HandleStreamSource(ctx)

	if recorder.Code != http.StatusOK || recorder.Body.String() != output {
		t.Fatalf("expected 200 %q, got %d %q", output, recorder.Code, recorder.Body.String())
	}
	for _, p := range []string{output, output + ".dtsh", output + ".gop"} {
		if !tracker.IsPathLeased(p) {
			t.Fatalf("expected %q to be pinned by the stream's source lease", p)
		}
	}
	if !tracker.IsAssetLeased(leases.AssetKey{Type: "vod", Hash: "override-lease-int"}) {
		t.Fatal("expected the VOD asset to be leased")
	}
	if tracker.DegradedVodCleanupActive() {
		t.Fatal("the override lease must be resolved, not degraded")
	}
}

func TestHandlePlayRewriteUsesLocalSourceOverride(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")
	setProcessingSourceOverride("vod+clip-runtime", "/var/lib/frameworks/edge-storage/clips/stream/hash.mkv")
	t.Cleanup(func() { clearProcessingSourceOverride("vod+clip-runtime") })

	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		t.Fatalf("local source override should be resolved locally, forwarded trigger: %+v", trigger)
		return nil, nil
	})

	ctx, recorder := newWebhookContext("vod+clip-runtime\n::1\nHTTP\nhttp://localhost/json_vod+clip-runtime.js")
	HandlePlayRewrite(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}
	if got := recorder.Body.String(); got != "vod+clip-runtime" {
		t.Fatalf("expected local play rewrite response, got %q", got)
	}
}

func TestTriggerHandlersRejectMalformedPayloads(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	tests := []struct {
		name     string
		body     string
		handler  func(*gin.Context)
		status   int
		response string
		raw      bool
	}{
		{
			name:     "push_rewrite",
			body:     "rtmp://ingest/app\nexample.com",
			handler:  HandlePushRewrite,
			status:   http.StatusBadRequest,
			response: "invalid trigger payload",
		},
		{
			name:     "play_rewrite",
			body:     "stream-name\n192.0.2.10\nHLS",
			handler:  HandlePlayRewrite,
			status:   http.StatusBadRequest,
			response: "invalid trigger payload",
		},
		{
			name:     "user_new",
			body:     "vod+abc123\n192.0.2.20\nconn-1\nHLS",
			handler:  HandleUserNew,
			status:   http.StatusBadRequest,
			response: "invalid trigger payload",
		},
		{
			name:     "user_end",
			body:     "sess-1\nvod+abc123\nHLS\n192.0.2.20",
			handler:  HandleUserEnd,
			status:   http.StatusOK,
			response: "OK",
			raw:      true,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			called := false
			stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
				called = true
				if test.raw {
					if trigger.GetRawMistWebhook() == nil {
						t.Fatalf("expected raw Mist webhook payload, got %T", trigger.GetTriggerPayload())
					}
					if string(trigger.GetRawMistWebhook().GetPayloadRaw()) != test.body {
						t.Fatalf("raw payload mismatch: got %q", string(trigger.GetRawMistWebhook().GetPayloadRaw()))
					}
				}
				return &control.MistTriggerResult{}, nil
			})

			ctx, recorder := newWebhookContext(test.body)
			test.handler(ctx)

			if recorder.Code != test.status {
				t.Fatalf("expected status %d, got %d", test.status, recorder.Code)
			}
			if recorder.Body.String() != test.response {
				t.Fatalf("expected response %q, got %q", test.response, recorder.Body.String())
			}
			if called != test.raw {
				t.Fatalf("forwarded=%v, want %v", called, test.raw)
			}
		})
	}
}

func TestDurableTriggerHandlerRefusesWalFailure(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		return nil, errors.New("wal unavailable")
	})

	ctx, recorder := newWebhookContext("sess-1\nvod+abc123\nHLS\n192.0.2.20\n10\n20\n30\ntag-a")
	HandleUserEnd(ctx)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status 503, got %d", recorder.Code)
	}
}

// USER_END carries no request URL. A viewer of motion JPEG was admitted by the .mjpg URL of its
// USER_NEW, and its end arrives with the JPG connector alone.
func TestMotionJPEGViewerEndIsForwarded(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	var forwarded []string
	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		forwarded = append(forwarded, trigger.GetTriggerType())
		return &control.MistTriggerResult{Response: "true"}, nil
	})

	ctx, _ := newWebhookContext("live+stream-1\n192.0.2.20\nconn-1\nJPG\nhttp://example.com/live+stream-1.mjpg\nsess-1")
	HandleUserNew(ctx)
	ctx, recorder := newWebhookContext("sess-1\nlive+stream-1\nJPG\n192.0.2.20\n17\n4096\n0\ntags")
	HandleUserEnd(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("USER_END status = %d, want 200", recorder.Code)
	}
	if want := []string{"USER_NEW", "USER_END"}; !slices.Equal(forwarded, want) {
		t.Fatalf("forwarded %v, want %v: an admitted motion JPEG viewer is never counted out", forwarded, want)
	}
}

func TestUserViewerHandlersIgnoreNonPlaybackConnectors(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	tests := []struct {
		name     string
		body     string
		handler  func(*gin.Context)
		response string
	}{
		{
			name:     "user_new_thumbvtt",
			body:     "live+stream-1\n192.0.2.20\nconn-1\nThumbVTT\nhttp://example.com/thumbs.vtt\nsess-1",
			handler:  HandleUserNew,
			response: "true",
		},
		{
			name:     "user_end_thumbvtt",
			body:     "sess-1\nlive+stream-1\nThumbVTT\n192.0.2.20\n17\n0\n0\ntags",
			handler:  HandleUserEnd,
			response: "OK",
		},
		{
			name:     "user_new_http",
			body:     "live+stream-1\n192.0.2.20\nconn-2\nHTTP\nhttp://example.com/poster.jpg\nsess-2",
			handler:  HandleUserNew,
			response: "true",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			forwarded := false
			stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
				forwarded = true
				return &control.MistTriggerResult{Response: "forwarded"}, nil
			})

			ctx, recorder := newWebhookContext(test.body)
			test.handler(ctx)

			if recorder.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d", recorder.Code)
			}
			if recorder.Body.String() != test.response {
				t.Fatalf("expected response %q, got %q", test.response, recorder.Body.String())
			}
			if forwarded {
				t.Fatalf("expected non-viewer connector not to be forwarded")
			}
		})
	}
}

func TestHandlePlayRewriteAllowsLocalProcessingJob(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	const streamName = "processing+artifact123"
	pendingJobsMu.Lock()
	pendingJobs[streamName] = make(chan ProcessingPushEndEvent, 1)
	pendingJobsMu.Unlock()
	t.Cleanup(func() {
		pendingJobsMu.Lock()
		delete(pendingJobs, streamName)
		pendingJobsMu.Unlock()
	})

	forwarded := false
	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		forwarded = true
		return &control.MistTriggerResult{Response: "should-not-forward"}, nil
	})

	ctx, recorder := newWebhookContext(streamName + "\n172.18.0.10\nJSON\nhttp://mistserver/json_" + streamName + ".js")
	HandlePlayRewrite(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}
	if recorder.Body.String() != streamName {
		t.Fatalf("expected response %q, got %q", streamName, recorder.Body.String())
	}
	if forwarded {
		t.Fatal("expected local processing PLAY_REWRITE to bypass Foghorn")
	}
}

func TestHandleStreamProcessUsesLocalOverride(t *testing.T) {
	setupTriggerTest(t, "tenant-39b")

	const streamName = "processing+artifact123"
	const override = `[{"process":"AV","codec":"H264","track_select":"video=maxbps"}]`

	if err := setProcessingProcessOverride(streamName, override, "test-job", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("set process override: %v", err)
	}
	t.Cleanup(func() {
		clearProcessingProcessOverride(streamName)
	})

	forwarded := false
	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		forwarded = true
		return &control.MistTriggerResult{Response: "should-not-be-used"}, nil
	})

	// Every runtime profile gets the override verbatim: MistProcAV picks a
	// hardware codec the node has (NVIDIA, QSV, VAAPI, VideoToolbox) and falls
	// back to software on its own.
	for profile, want := range map[string]string{
		"cuda":     override,
		"cpu":      override,
		"openvino": override,
		"coreml":   override,
	} {
		appconfigtest.Setenv(t, "MIST_ONNX_PROFILE", profile)
		ctx, recorder := newWebhookContext(streamName)
		HandleStreamProcess(ctx)

		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: expected status 200, got %d", profile, recorder.Code)
		}
		if recorder.Body.String() != want {
			t.Fatalf("%s: expected override response %q, got %q", profile, want, recorder.Body.String())
		}
	}
	if forwarded {
		t.Fatal("expected local override to bypass Foghorn forwarding")
	}
}

// Mist's LIVEPEER_SEGMENT_COMPLETE carries exactly 15 fields and no codec
// (fork_trigger_capabilities.h). The billing event must still name one:
// Periscope quarantines segments with an empty output_codec.
func TestLivepeerSegmentCompleteReportsH264ForMistPayload(t *testing.T) {
	setupTriggerTest(t, "tenant-lp")

	var sent *ipcpb.MistTrigger
	stubSendMistTrigger(t, func(trigger *ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		sent = trigger
		return &control.MistTriggerResult{}, nil
	})

	payload := strings.Join([]string{
		"live+stream", "session-1", "7", "42000", "2000", "1280", "720", "250000",
		"600000", "3", "1", "https://gateway.example", "180", "11.1",
		`[{"name":"360p","width":640,"height":360}]`,
	}, "\n")
	ctx, recorder := newWebhookContext(payload)
	HandleLivepeerSegmentComplete(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	billing := sent.GetProcessBilling()
	if billing == nil {
		t.Fatal("no billing event forwarded")
	}
	if got := billing.GetOutputCodec(); got != "h264" {
		t.Fatalf("output codec = %q, want h264", got)
	}
	if got := billing.GetProcessType(); got != "Livepeer" {
		t.Fatalf("process type = %q, want Livepeer", got)
	}
}
