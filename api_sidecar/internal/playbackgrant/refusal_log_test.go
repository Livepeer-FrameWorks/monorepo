package playbackgrant

import (
	"testing"
	"time"

	"frameworks/api_sidecar/internal/playbackgrant/playbackgranttest"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/prometheus/client_golang/prometheus/testutil"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// Every refusal on the grant names the token's key ID and the reason: a new
// session refused on the grant, a held session refused on a newer grant, a
// session of a revoked stream, and the re-run Mist sends for a refused session.
func TestGrantRefusalLogCarriesKidAndReason(t *testing.T) {
	m := &recordingMist{}
	store, _ := newTestStore(t, m, nil)
	logger, hook := logtest.NewNullLogger()
	store.logger = logger
	key := playbackgranttest.NewSigningKey(t, "kid-a")
	other := playbackgranttest.NewSigningKey(t, "kid-retired")
	jwtKind := ipcpb.PlaybackGrantPolicyKind_PLAYBACK_GRANT_POLICY_KIND_JWT
	store.ApplyGrant(playbackgranttest.Grant("live+s", jwtKind, []playbackgranttest.SigningKey{key}, "pb"))

	unknownKid := testutil.ToFloat64(grantRefusals.WithLabelValues("jwt-unknown-kid"))
	revokedCount := testutil.ToFloat64(grantRefusals.WithLabelValues(refusalReasonRevoked))
	retired := other.Token(t, "v", time.Now().Add(time.Hour))
	d := store.DecideNewSession(&ipcpb.ViewerConnectTrigger{StreamName: "live+s", ViewerToken: retired})
	if d.Allow || d.Reason != "jwt-unknown-kid" || d.Kid != "kid-retired" {
		t.Fatalf("new session on a retired key = %+v, want refused jwt-unknown-kid with kid-retired", d)
	}
	if got := testutil.ToFloat64(grantRefusals.WithLabelValues("jwt-unknown-kid")) - unknownKid; got != 1 {
		t.Fatalf("jwt-unknown-kid refusals counted %v, want 1", got)
	}
	// An origin refusal still names the token's key.
	good := "https://other.example"
	originGrant := playbackgranttest.Grant("live+o", jwtKind, []playbackgranttest.SigningKey{key}, "po")
	originGrant.Policy.AllowedOrigins = []string{"https://site.example"}
	store.ApplyGrant(originGrant)
	d = store.DecideNewSession(&ipcpb.ViewerConnectTrigger{StreamName: "live+o", ViewerToken: key.Token(t, "v", time.Now().Add(time.Hour)), Origin: &good, Referer: new(string)})
	if d.Allow || d.Reason != "origin-not-allowed" || d.Kid != "kid-a" {
		t.Fatalf("origin refusal = %+v, want origin-not-allowed with kid-a", d)
	}

	valid := key.Token(t, "v", time.Now().Add(time.Hour))
	store.AdmitSession(&ipcpb.ViewerConnectTrigger{StreamName: "live+s", Host: "192.0.2.1", ViewerToken: valid, Connector: "HLS", SessionId: "s-held"}, false)
	store.ApplyGrant(&ipcpb.PlaybackGrant{InternalName: "live+s", Revoked: true, RevokedReason: "stream deleted"})
	var revoked bool
	for _, e := range hook.AllEntries() {
		if e.Message == "Playback session refused on the updated grant" && e.Data["session_id"] == "s-held" {
			revoked = true
			if e.Data["kid"] != "kid-a" || e.Data["reason"] == "" {
				t.Fatalf("revoked session's refusal log = %v, want kid-a and a reason", e.Data)
			}
		}
	}
	if !revoked {
		t.Fatal("no refusal logged for the revoked stream's session")
	}
	if got := testutil.ToFloat64(grantRefusals.WithLabelValues(refusalReasonRevoked)) - revokedCount; got != 1 {
		t.Fatalf("revoked refusals counted %v, want 1", got)
	}
	refusal, ok := store.Refused("s-held")
	if !ok || refusal.Kid != "kid-a" || refusal.Reason == "" {
		t.Fatalf("re-run refusal = %+v %t, want kid-a and the reason", refusal, ok)
	}
}
