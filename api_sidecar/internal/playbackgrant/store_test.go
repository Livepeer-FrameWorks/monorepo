package playbackgrant

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/playbackgrant/playbackgranttest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/protobuf/types/known/timestamppb"
)

type recordingMist struct {
	mu      sync.Mutex
	calls   [][]string
	live    []mist.ViewerSession
	stopped [][]string
}

func (m *recordingMist) InvalidateSessionIDs(_ context.Context, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, slices.Clone(ids))
	return nil
}

func (m *recordingMist) ViewerSessions(context.Context) ([]mist.ViewerSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.live), nil
}

func (m *recordingMist) StopSessionsMultipleContext(_ context.Context, streams []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = append(m.stopped, slices.Clone(streams))
	return nil
}

func (m *recordingMist) stoppedStreams() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, call := range m.stopped {
		out = append(out, call...)
	}
	slices.Sort(out)
	return out
}

func (m *recordingMist) invalidated() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, call := range m.calls {
		out = append(out, call...)
	}
	slices.Sort(out)
	return out
}

type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time { return c.now }

func newTestStore(t *testing.T, m MistSessions, jitter func(time.Duration) time.Duration) (*Store, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Now()}
	return NewStore(Options{Mist: m, Now: clock.Now, Jitter: jitter, Async: func(f func()) { f() }}), clock
}

func viewer(stream, host, token, sessionID string) *ipcpb.ViewerConnectTrigger {
	return &ipcpb.ViewerConnectTrigger{StreamName: stream, Host: host, ViewerToken: token, Connector: "HLS", SessionId: sessionID}
}

func TestSessionTokenReadsTheURLTheWayMistDoes(t *testing.T) {
	for url, want := range map[string]string{
		"http://e/hls/x/index.m3u8":                   "",
		"http://e/hls/x/1/0.ts?tkn=abc":               "abc",
		"http://e/hls/x/1/0.ts?sid=s1":                "s1",
		"http://e/hls/x/1/0.ts?sessId=s2":             "s2",
		"http://e/hls/x/index.m3u8?tkn=abc&jwt=token": "token",
	} {
		if got := SessionToken(url); got != want {
			t.Errorf("SessionToken(%q) = %q, want %q", url, got, want)
		}
	}
}

// A webhook policy change sends every session back to Foghorn, one at a time
// over the recheck window; a second change before they are due does not add
// a second recheck for the same session.
func TestWebhookPolicyChangeSpreadsRechecksAndCoalesces(t *testing.T) {
	m := &recordingMist{}
	var offsets []time.Duration
	store, clock := newTestStore(t, m, func(window time.Duration) time.Duration {
		d := time.Duration(len(offsets)+1) * window / 10
		offsets = append(offsets, d)
		return d
	})
	store.ApplyGrant(playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"))
	for i, id := range []string{"a", "b", "c"} {
		store.AdmitSession(viewer("live+s", "192.0.2."+string(rune('1'+i)), "tkn-"+id, id), false)
	}
	hook := playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_CONNECTED, nil, "pb")
	store.ApplyGrant(hook)
	if got := m.invalidated(); len(got) != 0 {
		t.Fatalf("policy change invalidated %v at once; rechecks must be spread", got)
	}
	store.RecheckStreams([]string{"live+s"})
	if len(offsets) != 3 {
		t.Fatalf("scheduled %d rechecks, want one per session", len(offsets))
	}
	clock.now = clock.now.Add(recheckWindow / 10)
	store.Tick()
	if got := m.invalidated(); len(got) != 1 {
		t.Fatalf("after the first slot %d sessions were rechecked, want 1", len(got))
	}
	clock.now = clock.now.Add(recheckWindow)
	store.Tick()
	if got := m.invalidated(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("rechecked %v, want each session once", got)
	}
}

// Sessions admitted on the grant while Foghorn was unreachable are sent back
// to Foghorn once the control stream returns, which accounts and re-decides
// them; sessions Foghorn admitted are left alone.
func TestReconnectSendsLocallyAdmittedSessionsToFoghorn(t *testing.T) {
	m := &recordingMist{}
	store, clock := newTestStore(t, m, func(time.Duration) time.Duration { return 0 })
	store.fetch = func(_ context.Context, internal string) (*ipcpb.PlaybackGrant, error) {
		return playbackgranttest.Grant(internal, ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"), nil
	}
	store.ApplyGrant(playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"))
	store.AdmitSession(viewer("live+s", "192.0.2.1", "tkn-f", "by-foghorn"), false)
	store.AdmitSession(viewer("live+s", "192.0.2.2", "tkn-l", "on-grant"), true)
	store.rebuiltOnce = true
	store.ControlConnected(context.Background())
	clock.now = clock.now.Add(time.Second)
	store.Tick()
	if got := m.invalidated(); !slices.Equal(got, []string{"on-grant"}) {
		t.Fatalf("rechecked %v, want only the session admitted on the grant", got)
	}
	store.ControlConnected(context.Background())
	clock.now = clock.now.Add(time.Second)
	store.Tick()
	if got := m.invalidated(); len(got) != 1 {
		t.Fatalf("a second reconnect rechecked again: %v", got)
	}
}

// Foghorn's decision on a stream, named by a requested name or the Mist name,
// sends back only that stream's sessions admitted on the grant.
func TestFoghornDecisionHandsBackOnlyThatStreamsGrantSessions(t *testing.T) {
	m := &recordingMist{}
	store, clock := newTestStore(t, m, func(time.Duration) time.Duration { return 0 })
	store.ApplyGrant(playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"))
	store.ApplyGrant(playbackgranttest.Grant("live+t", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pt"))
	store.AdmitSession(viewer("live+s", "192.0.2.1", "tkn-f", "by-foghorn"), false)
	store.AdmitSession(viewer("live+s", "192.0.2.2", "tkn-l", "on-grant"), true)
	store.AdmitSession(viewer("live+t", "192.0.2.3", "tkn-o", "other-stream"), true)
	store.FoghornDecided("pb")
	clock.now = clock.now.Add(time.Second)
	store.Tick()
	if got := m.invalidated(); !slices.Equal(got, []string{"on-grant"}) {
		t.Fatalf("handed back %v, want only live+s's session admitted on the grant", got)
	}
	store.FoghornDecided("live+s")
	clock.now = clock.now.Add(time.Second)
	store.Tick()
	if got := m.invalidated(); len(got) != 1 {
		t.Fatalf("a session already handed back was handed back again: %v", got)
	}
}

// A live stream nobody watched for longer than the idle limit keeps its
// grant, so its first viewers during a control outage are still admitted.
// Only a stream Mist no longer runs, or a stale Mist list, lets it go idle.
func TestGrantOfLiveStreamOutlivesIdleLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observe  func(*Store)
		keepsIt  bool
		lateList bool
	}{
		{"stream live on this edge", func(s *Store) { s.ObserveActiveStreams(map[string]struct{}{"live+s": {}}) }, true, false},
		{"stream not live on this edge", func(s *Store) { s.ObserveActiveStreams(map[string]struct{}{"live+other": {}}) }, false, false},
		{"no Mist list", func(*Store) {}, false, false},
		{"Mist list gone stale", func(s *Store) { s.ObserveActiveStreams(map[string]struct{}{"live+s": {}}) }, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, clock := newTestStore(t, &recordingMist{}, nil)
			store.ApplyGrant(playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"))
			tc.observe(store)
			for elapsed := time.Duration(0); elapsed <= grantIdleLimit+time.Minute; elapsed += time.Minute {
				clock.now = clock.now.Add(time.Minute)
				if !tc.lateList && elapsed%(2*time.Minute) == 0 {
					tc.observe(store)
				}
				store.Tick()
			}
			if got := store.DecideNewRequest("pb"); got.Allow != tc.keepsIt {
				t.Fatalf("after %s idle: allow=%v (%s), want %v", grantIdleLimit+time.Minute, got.Allow, got.Reason, tc.keepsIt)
			}
		})
	}
}

func TestExpiredGrantAndEndedSessionStopLocalAnswers(t *testing.T) {
	store, clock := newTestStore(t, &recordingMist{}, nil)
	grant := playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb")
	grant.ValidUntil = timestamppb.New(clock.now.Add(2 * time.Minute))
	store.ApplyGrant(grant)
	store.AdmitSession(viewer("live+s", "::ffff:192.0.2.1", "tkn", "sess"), false)
	url := "http://e/hls/pb/1/0.ts?tkn=tkn"
	if got, ok := store.ServeAdmitted("pb", "192.0.2.1", "HLS", url); !ok || got != "live+s" {
		t.Fatalf("admitted session = %q %v", got, ok)
	}
	if _, ok := store.ServeAdmitted("pb", "192.0.2.1", "WebRTC", url); ok {
		t.Fatal("another protocol was answered as the session")
	}
	store.EndSession("sess")
	if _, ok := store.ServeAdmitted("pb", "192.0.2.1", "HLS", url); ok {
		t.Fatal("ended session still answered")
	}
	store.AdmitSession(viewer("live+s", "192.0.2.1", "tkn", "sess2"), false)
	clock.now = clock.now.Add(3 * time.Minute)
	if _, ok := store.ServeAdmitted("pb", "192.0.2.1", "HLS", url); ok {
		t.Fatal("session answered past its grant's validity")
	}
	if d := store.DecideNewRequest("pb"); d.Allow {
		t.Fatal("new session admitted on an expired grant")
	}
}

// A revoked grant ends local answers for the stream and stops every Mist
// session of it, under each runtime name Mist lists a viewer of it with,
// including sessions this store never tied to a Mist session id. Other
// streams' sessions keep playing.
func TestRevokedGrantStopsEveryStreamSession(t *testing.T) {
	m := &recordingMist{live: []mist.ViewerSession{
		{SessionID: "s1", Host: "192.0.2.1", Stream: "live+s", Protocol: "HLS"},
		{SessionID: "untracked", Host: "192.0.2.1", Stream: "live+s", Protocol: "HLS"},
		{SessionID: "relay-name", Host: "192.0.2.9", Stream: "pull+s", Protocol: "HLS"},
		{SessionID: "s2", Host: "192.0.2.1", Stream: "live+other", Protocol: "HLS"},
	}}
	store, _ := newTestStore(t, m, nil)
	store.ApplyGrant(playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"))
	store.AdmitSession(viewer("live+s", "192.0.2.1", "t1", "s1"), false)
	store.AdmitSession(viewer("live+other", "192.0.2.1", "t2", "s2"), false)
	store.ApplyGrant(&ipcpb.PlaybackGrant{InternalName: "live+s", Revoked: true, RevokedReason: "stream deleted"})
	if got := m.stoppedStreams(); !slices.Equal(got, []string{"live+s", "pull+s"}) {
		t.Fatalf("stopped streams %v, want every runtime name of the revoked stream", got)
	}
	if _, refused := store.Refused("s1"); !refused {
		t.Fatal("the revoked stream's session is not refused on a re-run")
	}
	if _, ok := store.ServeAdmitted("pb", "192.0.2.1", "HLS", "http://e/hls/pb/0.ts?tkn=t1"); ok {
		t.Fatal("revoked stream still answered locally")
	}
}

// When Mist refuses the stop, the tracked sessions are invalidated instead so
// their re-run USER_NEW meets the local refusal.
func TestRevokedGrantInvalidatesTrackedSessionsWhenStopFails(t *testing.T) {
	m := &failingStopMist{}
	store, _ := newTestStore(t, m, nil)
	store.ApplyGrant(playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC, nil, "pb"))
	store.AdmitSession(viewer("live+s", "192.0.2.1", "t1", "s1"), false)
	store.ApplyGrant(&ipcpb.PlaybackGrant{InternalName: "live+s", Revoked: true, RevokedReason: "stream deleted"})
	if got := m.invalidated(); !slices.Equal(got, []string{"s1"}) {
		t.Fatalf("invalidated %v after a refused stop, want the tracked session", got)
	}
}

type failingStopMist struct{ recordingMist }

func (m *failingStopMist) StopSessionsMultipleContext(context.Context, []string) error {
	return errors.New("mist unavailable")
}

// A playback FrameWorks resolved carries its session as Mist's token and the viewer's JWT as
// fwjwt. The session is decided and re-checked on that JWT: a policy change that still admits
// its key keeps it, one that revokes the key ends it.
func TestFwjwtSessionIsCheckedOnItsJWTAcrossPolicyChanges(t *testing.T) {
	m := &recordingMist{}
	store, _ := newTestStore(t, m, nil)
	kept, revoked := playbackgranttest.NewSigningKey(t, "kid-kept"), playbackgranttest.NewSigningKey(t, "kid-revoked")
	jwtGrant := func(keys ...playbackgranttest.SigningKey) *ipcpb.PlaybackGrant {
		return playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_JWT, keys, "pb")
	}
	store.ApplyGrant(jwtGrant(kept, revoked))
	playback := func(key playbackgranttest.SigningKey, mistSession string) (*ipcpb.ViewerConnectTrigger, string) {
		session, err := mist.NewViewerSessionID()
		if err != nil {
			t.Fatal(err)
		}
		requestURL := "http://e/hls/pb/index.m3u8?tkn=" + session + "&fwjwt=" + key.Token(t, "v", time.Now().Add(time.Hour))
		return &ipcpb.ViewerConnectTrigger{StreamName: "live+s", Host: "192.0.2.1", ViewerToken: session, Connector: "HLS",
			SessionId: mistSession, RequestUrl: requestURL}, session
	}
	onKept, keptSession := playback(kept, "mist-kept")
	onRevoked, _ := playback(revoked, "mist-revoked")
	for _, vc := range []*ipcpb.ViewerConnectTrigger{onKept, onRevoked} {
		if d := store.DecideNewSession(vc); !d.Allow {
			t.Fatalf("session %s refused on its fwjwt: %s", vc.GetSessionId(), d.Reason)
		}
	}
	store.AdmitSession(onKept, false)
	store.AdmitSession(onRevoked, true)

	store.ApplyGrant(jwtGrant(kept))
	if got := m.invalidated(); !slices.Equal(got, []string{"mist-revoked"}) {
		t.Fatalf("invalidated %v after revoking kid-revoked, want only the session admitted on it", got)
	}
	if _, ok := store.ServeAdmitted("pb", "192.0.2.1", "HLS", "http://e/hls/pb/0.ts?tkn="+keptSession); !ok {
		t.Fatal("the session admitted on the kept key is no longer answered locally")
	}
}

func TestJWTSessionOnGrantChecksTokenAndOrigin(t *testing.T) {
	store, _ := newTestStore(t, &recordingMist{}, nil)
	key := playbackgranttest.NewSigningKey(t, "kid-1")
	grant := playbackgranttest.Grant("live+s", ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_JWT, []playbackgranttest.SigningKey{key}, "pb")
	grant.Policy.AllowedOrigins = []string{"https://site.example"}
	store.ApplyGrant(grant)
	good, bad := "https://site.example", "https://other.example"
	valid := key.Token(t, "v", time.Now().Add(time.Hour))
	expired := key.Token(t, "v", time.Now().Add(-time.Hour))
	cases := []struct {
		name   string
		vc     *ipcpb.ViewerConnectTrigger
		reason string
	}{
		{"valid", &ipcpb.ViewerConnectTrigger{StreamName: "live+s", ViewerToken: valid, Origin: &good, Referer: new(string)}, ""},
		{"expired", &ipcpb.ViewerConnectTrigger{StreamName: "live+s", ViewerToken: expired, Origin: &good, Referer: new(string)}, "jwt-expired"},
		{"missing token", &ipcpb.ViewerConnectTrigger{StreamName: "live+s", Origin: &good, Referer: new(string)}, "missing-token"},
		{"foreign origin", &ipcpb.ViewerConnectTrigger{StreamName: "live+s", ViewerToken: valid, Origin: &bad, Referer: new(string)}, "origin-not-allowed"},
		{"origin unobservable", &ipcpb.ViewerConnectTrigger{StreamName: "live+s", ViewerToken: valid}, "origin-unobservable"},
	}
	for _, c := range cases {
		d := store.DecideNewSession(c.vc)
		if d.Allow != (c.reason == "") || d.Reason != c.reason {
			t.Errorf("%s: allow=%v reason=%q, want reason %q", c.name, d.Allow, d.Reason, c.reason)
		}
	}
}

// A spent prepaid balance ends admission, not the show: running sessions stay
// up and keep their local answers, new sessions are refused, and a top-up
// lifts the block.
func TestSpentPrepaidBalanceKeepsRunningSessionsAndRefusesNewOnes(t *testing.T) {
	m := &recordingMist{live: []mist.ViewerSession{{SessionID: "s1", Host: "192.0.2.1", Stream: "live+s", Protocol: "HLS"}}}
	store, _ := newTestStore(t, m, nil)
	public := ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_PUBLIC
	store.ApplyGrant(playbackgranttest.Grant("live+s", public, nil, "pb"))
	store.AdmitSession(viewer("live+s", "192.0.2.1", "t1", "s1"), false)

	blocked := playbackgranttest.Grant("live+s", public, nil, "pb")
	blocked.NewSessionsBlocked = true
	store.ApplyGrant(blocked)

	if stopped, invalidated := m.stoppedStreams(), m.invalidated(); len(stopped) != 0 || len(invalidated) != 0 {
		t.Fatalf("spent balance touched running sessions: stopped %v, invalidated %v", stopped, invalidated)
	}
	if _, refused := store.Refused("s1"); refused {
		t.Fatal("the running session is refused on a re-run")
	}
	if _, ok := store.ServeAdmitted("pb", "192.0.2.1", "HLS", "http://e/hls/pb/0.ts?tkn=t1"); !ok {
		t.Fatal("the running session lost its local answer")
	}
	if d := store.DecideNewRequest("pb"); d.Allow {
		t.Fatal("a new request was admitted on a blocked grant")
	}
	if d := store.DecideNewSession(viewer("live+s", "192.0.2.2", "t2", "s2")); d.Allow {
		t.Fatal("a new session was admitted on a blocked grant")
	}

	store.ApplyGrant(playbackgranttest.Grant("live+s", public, nil, "pb"))
	if d := store.DecideNewSession(viewer("live+s", "192.0.2.2", "t2", "s2")); !d.Allow {
		t.Fatalf("a top-up did not lift the block: %s", d.Reason)
	}
}
