package handlers

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/playbackgrant"
	"frameworks/api_sidecar/internal/playbackgrant/playbackgranttest"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// grantBoundaryFixture holds a public grant for live+open, so any refusal
// below is the boundary under test and not the grant.
func grantBoundaryFixture(t *testing.T, answer func() (*control.MistTriggerResult, error)) {
	t.Helper()
	setupTriggerTest(t, "tenant-grant")
	store := installTestPlaybackGrants(t, &fakeMistSessions{}, noGrantFetch(t))
	store.ApplyGrant(playbackgranttest.Grant("live+open", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pbopen"))
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) { return answer() })
}

func notSent() (*control.MistTriggerResult, error) {
	return &control.MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT}, errors.New("gRPC control stream not connected")
}

func sentNoAnswer() (*control.MistTriggerResult, error) {
	return &control.MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT, Forwarded: true}, errors.New("blocking trigger timed out")
}

func foghornSaysUseGrant() (*control.MistTriggerResult, error) {
	return &control.MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, Action: ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT, Forwarded: true}, nil
}

func foghornFault() (*control.MistTriggerResult, error) {
	return &control.MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, Forwarded: true}, nil
}

const openRequest = "http://edge:8080/hls/pbopen/index.m3u8"

// A request Foghorn received may still be refused there after the edge
// admitted it, and a slow Foghorn's refusals must not be bypassed.
func TestPlayRewriteDoesNotAdmitOnGrantAfterForwardedTimeout(t *testing.T) {
	grantBoundaryFixture(t, sentNoAnswer)
	if code, body, _ := playRewrite(t, playRewriteBody("pbopen", "198.51.100.5", openRequest)); code != http.StatusServiceUnavailable {
		t.Fatalf("forwarded PLAY_REWRITE without an answer = %d %q, want 503", code, body)
	}
}

func TestPlayRewriteAdmitsOnGrantOnlyWhenNotSent(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func() (*control.MistTriggerResult, error)
		want   int
	}{
		"not sent":           {notSent, http.StatusOK},
		"sent, no answer":    {sentNoAnswer, http.StatusServiceUnavailable},
		"Foghorn fault":      {foghornFault, http.StatusServiceUnavailable},
		"Foghorn uses grant": {foghornSaysUseGrant, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			grantBoundaryFixture(t, tc.answer)
			code, body, _ := playRewrite(t, playRewriteBody("pbopen", "198.51.100.5", openRequest))
			if code != tc.want || (code == http.StatusOK && body != "live+open") {
				t.Fatalf("PLAY_REWRITE = %d %q, want %d", code, body, tc.want)
			}
		})
	}
}

func TestPlayRewriteAdmitsOnGrantWhenFoghornAnswersUseGrant(t *testing.T) {
	grantBoundaryFixture(t, foghornSaysUseGrant)
	code, body, action := playRewrite(t, playRewriteBody("pbopen", "198.51.100.5", openRequest))
	if code != http.StatusOK || body != "live+open" || action != "value" {
		t.Fatalf("use-grant PLAY_REWRITE = %d %q action %q, want the grant's mapping", code, body, action)
	}
}

// The edge's log says why Foghorn could not decide, whether the grant then
// admits the viewer or not.
func TestUseGrantReasonIsLogged(t *testing.T) {
	grantBoundaryFixture(t, func() (*control.MistTriggerResult, error) {
		result, err := foghornSaysUseGrant()
		result.Reason = "control_plane_timeout"
		return result, err
	})
	logs := logrustest.NewLocal(logger)
	playRewrite(t, playRewriteBody("pbopen", "198.51.100.5", openRequest))
	playRewrite(t, playRewriteBody("pbunknown", "198.51.100.6", "http://edge:8080/hls/pbunknown/index.m3u8"))
	userNew(t, userNewBody("live+open", "198.51.100.5", "tkn-open", "sess-open"))
	userNew(t, userNewBody("live+unknown", "198.51.100.6", "tkn-unknown", "sess-unknown"))
	logged := 0
	for _, entry := range logs.AllEntries() {
		if entry.Data["grant_basis"] == "use_grant" && entry.Data["foghorn_reason"] == "control_plane_timeout" {
			logged++
		}
	}
	if logged != 4 {
		t.Fatalf("%d of 4 use-grant decisions logged Foghorn's reason", logged)
	}
}

// A session Foghorn received but did not answer is not admitted: Helmsman
// denies it itself, so Mist never falls back to the trigger's on-fail default.
func TestUserNewDoesNotAdmitOnGrantAfterForwardedTimeout(t *testing.T) {
	grantBoundaryFixture(t, sentNoAnswer)
	if code, body, _ := userNew(t, userNewBody("live+open", "198.51.100.5", "tkn-open", "sess-open")); code != http.StatusOK || body != "false" {
		t.Fatalf("forwarded USER_NEW without an answer = %d %q, want 200 false", code, body)
	}
}

func TestUserNewAdmitsOnGrantOnlyWhenNotSent(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func() (*control.MistTriggerResult, error)
		want   string
	}{
		"not sent":           {notSent, "true"},
		"sent, no answer":    {sentNoAnswer, "false"},
		"Foghorn fault":      {foghornFault, "false"},
		"Foghorn uses grant": {foghornSaysUseGrant, "true"},
	} {
		t.Run(name, func(t *testing.T) {
			grantBoundaryFixture(t, tc.answer)
			code, body, _ := userNew(t, userNewBody("live+open", "198.51.100.5", "tkn-open", "sess-open"))
			if code != http.StatusOK || body != tc.want {
				t.Fatalf("USER_NEW = %d %q, want 200 %q", code, body, tc.want)
			}
		})
	}
}

func TestUserNewAdmitsOnGrantWhenFoghornAnswersUseGrant(t *testing.T) {
	grantBoundaryFixture(t, foghornSaysUseGrant)
	code, body, action := userNew(t, userNewBody("live+open", "198.51.100.5", "tkn-open", "sess-open"))
	if code != http.StatusOK || body != "true" || action != "value" {
		t.Fatalf("use-grant USER_NEW = %d %q action %q, want admitted", code, body, action)
	}
}

// Use-grant is an answer to Helmsman only. Without a grant that admits the
// request, Mist gets an unavailable PLAY_REWRITE, which stays retryable, and a
// denied USER_NEW, never the use-grant action.
func TestUseGrantIsNeverSentToMist(t *testing.T) {
	grantBoundaryFixture(t, foghornSaysUseGrant)
	if code, _, action := playRewrite(t, playRewriteBody("pbunknown", "198.51.100.6", "http://edge:8080/hls/pbunknown/index.m3u8")); code != http.StatusServiceUnavailable || action != "" {
		t.Fatalf("PLAY_REWRITE without a grant = %d action %q, want 503 without an action", code, action)
	}
	if code, body, action := userNew(t, userNewBody("live+unknown", "198.51.100.6", "tkn-unknown", "sess-unknown")); code != http.StatusOK || body != "false" || action != "deny" {
		t.Fatalf("USER_NEW without a grant = %d %q action %q, want 200 false with deny", code, body, action)
	}
	for _, errorCode := range []ipcpb.IngestErrorCode{ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, ipcpb.IngestErrorCode_INGEST_ERROR_NONE} {
		ctx, rec := newWebhookContext("")
		respondMistResult(ctx, &control.MistTriggerResult{Abort: true, ErrorCode: errorCode, Action: ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_USE_GRANT}, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Mist-Trigger-Action") != "" {
			t.Fatalf("use-grant with %s relayed to Mist as %d %q", errorCode, rec.Code, rec.Header().Get("X-Mist-Trigger-Action"))
		}
	}
}

// An older Helmsman reads the answer through the abort path, which turns the
// internal code into the unavailable answer before it looks at any action.
// That path is what keeps a new Foghorn safe for it, so it must not change.
func TestOldHelmsmanReadsUseGrantAsUnavailable(t *testing.T) {
	answer := &control.MistTriggerResult{Abort: true, ErrorCode: ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, Action: ipcpb.MistTriggerAction(99)}
	ctx, rec := newWebhookContext("")
	respondMistResult(ctx, answer, ipcpb.MistTriggerAction_MIST_TRIGGER_ACTION_DENY)
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "trigger handler unavailable" {
		t.Fatalf("internal code with an unknown action = %d %q, want the unavailable answer", rec.Code, rec.Body.String())
	}
	// Without a grant store, as on a Helmsman that holds no grants, the
	// use-grant answer is the unavailable answer too.
	setupTriggerTest(t, "tenant-grant")
	playbackGrants = nil
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) { return foghornSaysUseGrant() })
	if code, _, _ := playRewrite(t, playRewriteBody("pbopen", "198.51.100.5", openRequest)); code != http.StatusServiceUnavailable {
		t.Fatalf("use-grant without a grant store = %d, want 503", code)
	}
}

// A session admitted on a use-grant answer while the control stream stays up
// goes back to Foghorn once Foghorn decides that stream's triggers again,
// and not before: while Foghorn keeps answering use-grant, no session start
// is re-run for it.
func TestUseGrantSessionIsHandedBackWhenFoghornDecidesTheStreamAgain(t *testing.T) {
	setupTriggerTest(t, "tenant-grant")
	sessions := &fakeMistSessions{}
	store := playbackgrant.NewStore(playbackgrant.Options{
		Logger: logger, Mist: sessions, Fetch: noGrantFetch(t), Async: func(f func()) { f() },
		Jitter: func(time.Duration) time.Duration { return 0 },
	})
	installPlaybackGrants(store)
	t.Cleanup(func() {
		playbackGrants = nil
		control.SetPlaybackGrantSessions(nil)
	})
	store.ApplyGrant(playbackgranttest.Grant("live+open", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pbopen"))
	answer := foghornSaysUseGrant
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) { return answer() })

	if code, body, _ := userNew(t, userNewBody("live+open", "198.51.100.5", "tkn-open", "sess-open")); code != http.StatusOK || body != "true" {
		t.Fatalf("use-grant USER_NEW = %d %q, want admitted", code, body)
	}
	// Foghorn still cannot decide: another viewer's request is answered
	// use-grant too, and the held session stays where it is.
	playRewrite(t, playRewriteBody("pbopen", "198.51.100.6", openRequest))
	store.Tick()
	if got := sessions.invalidatedIDs(); len(got) != 0 {
		t.Fatalf("sessions %v were re-run while Foghorn still answers use-grant", got)
	}

	answer = func() (*control.MistTriggerResult, error) {
		return &control.MistTriggerResult{Response: "live+open", Forwarded: true}, nil
	}
	if code, body, _ := playRewrite(t, playRewriteBody("pbopen", "198.51.100.7", openRequest)); code != http.StatusOK || body != "live+open" {
		t.Fatalf("PLAY_REWRITE decided by Foghorn = %d %q", code, body)
	}
	store.Tick()
	if got := sessions.invalidatedIDs(); !slices.Equal(got, []string{"sess-open"}) {
		t.Fatalf("handed back %v once Foghorn decided the stream, want [sess-open]", got)
	}

	// The re-run USER_NEW meets use-grant again: the session stays admitted
	// and is not re-run until Foghorn decides the stream once more.
	answer = foghornSaysUseGrant
	if code, _, _ := userNew(t, userNewBody("live+open", "198.51.100.5", "tkn-open", "sess-open")); code != http.StatusOK {
		t.Fatalf("re-run USER_NEW on use-grant = %d, want admitted", code)
	}
	store.Tick()
	if got := sessions.invalidatedIDs(); len(got) != 1 {
		t.Fatalf("re-run again while Foghorn answers use-grant: %v", got)
	}
}

// Mist runs no USER_NEW for a DTSC play, so on the grant its credential is
// checked when the play is resolved: the name alone never opens a protected
// stream, and a revoked or foreign token does not either.
func TestDTSCPlayOnGrantNeedsThePolicysCredential(t *testing.T) {
	setupTriggerTest(t, "tenant-grant")
	store := installTestPlaybackGrants(t, &fakeMistSessions{}, noGrantFetch(t))
	key, foreign := playbackgranttest.NewSigningKey(t, "kid-1"), playbackgranttest.NewSigningKey(t, "kid-2")
	store.ApplyGrant(playbackgranttest.Grant("live+jwt", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_JWT, []playbackgranttest.SigningKey{key}, "pbjwt"))
	store.ApplyGrant(playbackgranttest.Grant("live+open", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pbopen"))
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) { return foghornSaysUseGrant() })
	expires := time.Now().Add(time.Hour)
	for name, tc := range map[string]struct {
		requested, query, want string
	}{
		"protected, no token":      {"pbjwt", "", ""},
		"protected, foreign token": {"pbjwt", "?fwjwt=" + foreign.Token(t, "pbjwt", expires), ""},
		"protected, its token":     {"pbjwt", "?fwjwt=" + key.Token(t, "pbjwt", expires), "live+jwt"},
		"public":                   {"pbopen", "", "live+open"},
	} {
		t.Run(name, func(t *testing.T) {
			code, body, _ := playRewrite(t, tc.requested+"\n198.51.100.5\nDTSC\ndtsc://edge:4200/"+tc.requested+tc.query)
			if tc.want == "" {
				if code == http.StatusOK {
					t.Fatalf("DTSC play = %d %q, want it refused", code, body)
				}
			} else if code != http.StatusOK || body != tc.want {
				t.Fatalf("DTSC play = %d %q, want %q", code, body, tc.want)
			}
		})
	}
}
