package triggers

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// The PLAY_REWRITE and USER_NEW payloads in testdata/play_payloads were
// recorded from a Mist build that counts an SRT play on the protocol port as
// a viewer session, one play each with a JWT and a tkn in its request URL.
// Foghorn answered each PLAY_REWRITE with the stream's runtime name
// (live+<internal>_fw1p_<id>, or the pull stream), as it does once
// playbackSourceRuntime names one, so USER_NEW reports that name.
//
// USER_NEW carries the request URL and token whole, and both requests of a
// play give the same webhook decision key, while the body the customer's
// endpoint receives for USER_NEW still names the stream as Mist reported it.
func TestRecordedPlayPayloadsGiveOneWebhookDecisionKey(t *testing.T) {
	read := func(t *testing.T, dir, name string) []byte {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("testdata", "play_payloads", dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, dir := range []string{"srt_playback_id", "rtmp", "hls"} {
		t.Run(dir, func(t *testing.T) {
			jwt := strings.TrimSpace(string(read(t, dir, "jwt.txt")))
			resolved := strings.TrimSpace(string(read(t, dir, "resolved.txt")))
			playTrigger, err := mist.ParseTriggerToProtobuf(mist.TriggerPlayRewrite, read(t, dir, "play_rewrite.txt"), "node", logging.NewLogger())
			if err != nil {
				t.Fatal(err)
			}
			userTrigger, err := mist.ParseTriggerToProtobuf(mist.TriggerUserNew, read(t, dir, "user_new.txt"), "node", logging.NewLogger())
			if err != nil {
				t.Fatal(err)
			}
			playViewer, session := playRewritePolicyViewer(playTrigger.GetPlayRewrite(), resolved), userTrigger.GetViewerConnect()
			for name, viewer := range map[string]*ipcpb.ViewerConnectTrigger{"PLAY_REWRITE": playViewer, "USER_NEW": session} {
				if got := mist.ViewerJWT(viewer.GetRequestUrl(), viewer.GetViewerToken()); got != jwt {
					t.Errorf("%s token is %d bytes, want the %d-byte JWT whole", name, len(got), len(jwt))
				}
				if !strings.Contains(viewer.GetRequestUrl(), "tkn=") {
					t.Errorf("%s request URL %q lacks its tkn", name, viewer.GetRequestUrl())
				}
			}

			r := newWebhookUserAgentReceiver(t, http.StatusNoContent)
			playKey := playbackWebhookRequestKey("tenant", mist.ExtractInternalName(resolved), r.policy, playViewer, "")
			sessionKey := playbackWebhookRequestKey("tenant", mist.ExtractInternalName(session.GetStreamName()), r.policy, session, "")
			if playKey != sessionKey {
				t.Errorf("decision keys differ:\n PLAY_REWRITE stream=%q host=%q url=%q origin=%q referer=%q ua=%v\n USER_NEW     stream=%q host=%q url=%q origin=%q referer=%q ua=%v",
					playViewer.GetStreamName(), playViewer.GetHost(), playViewer.GetRequestUrl(), playViewer.GetOrigin(), playViewer.GetReferer(), playViewer.UserAgent,
					session.GetStreamName(), session.GetHost(), session.GetRequestUrl(), session.GetOrigin(), session.GetReferer(), session.UserAgent)
			}

			r.p.enforceWebhookPolicy(context.Background(), mist.ExtractInternalName(session.GetStreamName()), session, r.policy)
			if len(r.bodies) != 1 {
				t.Fatalf("webhook calls = %d, want 1", len(r.bodies))
			}
			var body map[string]any
			if err := json.Unmarshal(r.bodies[0], &body); err != nil {
				t.Fatal(err)
			}
			delete(body, "timestamp")
			want := map[string]any{
				"streamName": session.GetStreamName(), "sessionId": session.GetSessionId(), "viewerIp": session.GetHost(),
				"requestUrl": session.GetRequestUrl(), "viewerToken": jwt, "connector": session.GetConnector(),
				"origin": session.GetOrigin(), "referer": session.GetReferer(),
			}
			if session.UserAgent != nil {
				want["userAgent"] = session.GetUserAgent()
			}
			if len(body) != len(want) {
				t.Errorf("webhook body fields %v, want %v", body, want)
			}
			for field, value := range want {
				if body[field] != value {
					t.Errorf("webhook body %s = %#v, want %#v", field, body[field], value)
				}
			}
		})
	}
}
