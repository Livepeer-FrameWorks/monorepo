package triggers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// Each viewer denial says enough to tell an expired token from a wrong key,
// audience or origin without the token itself: the key ID, the tenant, the
// stream, how late an expired token was, which key cause and only the host of
// a disallowed origin.
func TestPlaybackDenyLogSeparatesExpiredFromWrongKeyAudienceAndOrigin(t *testing.T) {
	priv, pub := mustGeneratePlaybackAuthKey(t)
	const tenant, stream = "tenant-deny-log", "live+deny-log"
	policy := func(allowedKids []string, origins []string) *commodorepb.ResolvePlaybackPolicyResponse {
		return &commodorepb.ResolvePlaybackPolicyResponse{
			Type: "jwt", TenantId: tenant, AllowedOrigins: origins,
			JwtPolicy: &commodorepb.PlaybackJwtPolicy{
				ActiveKeys:       []*commodorepb.PlaybackSigningKey{{Kid: "kid-active", PublicKeyPem: pub}},
				AllowedKids:      allowedKids,
				RequiredAudience: []string{"player"},
			},
		}
	}
	mint := func(kid string, exp time.Time, aud string) string {
		return mintJWTWithClaims(t, priv, kid, jwt.MapClaims{"exp": exp.Unix(), "aud": aud})
	}
	future := time.Now().Add(time.Hour)
	origin := "https://embed.example.com:8443"
	for name, tc := range map[string]struct {
		token   string
		policy  *commodorepb.ResolvePlaybackPolicyResponse
		origin  *string
		reason  string
		kid     string
		fields  map[string]any
		without []string
	}{
		"expired": {
			token: mint("kid-active", time.Now().Add(-5*time.Minute), "player"), policy: policy(nil, nil),
			reason: "jwt-expired", kid: "kid-active", fields: map[string]any{"seconds_past_expiry": int64(300)},
		},
		"kid not allowed": {
			token: mint("kid-active", future, "player"), policy: policy([]string{"kid-other"}, nil),
			reason: "jwt-unknown-kid", kid: "kid-active", fields: map[string]any{"kid_cause": "not_allowed"},
		},
		"kid not active": {
			token: mint("kid-retired", future, "player"), policy: policy(nil, nil),
			reason: "jwt-unknown-kid", kid: "kid-retired", fields: map[string]any{"kid_cause": "not_active"},
		},
		"wrong audience": {
			token: mint("kid-active", future, "someone-else"), policy: policy(nil, nil),
			reason: "jwt-aud-mismatch", kid: "kid-active", without: []string{"seconds_past_expiry", "kid_cause"},
		},
		"origin": {
			token: mint("kid-active", future, "player"), policy: policy(nil, []string{"https://allowed.example"}), origin: &origin,
			reason: "origin-not-allowed", fields: map[string]any{"origin_host": "embed.example.com"}, without: []string{"detail"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			logger, hook := logtest.NewNullLogger()
			viewer := &ipcpb.ViewerConnectTrigger{
				StreamName: stream, SessionId: "sess-1", Connector: "HLS", Host: "198.51.100.9",
				RequestUrl: "http://edge/hls/" + stream + "/index.m3u8?jwt=" + tc.token, ViewerToken: tc.token, Origin: tc.origin,
			}
			d := EvaluatePlaybackPolicyDetailed(context.Background(), logger, stream, viewer, tc.policy, nil)
			if d.Allowed || d.Reason != tc.reason {
				t.Fatalf("decision = allowed %t reason %q, want deny %q", d.Allowed, d.Reason, tc.reason)
			}
			var entry *logrus.Entry
			for _, e := range hook.AllEntries() {
				if e.Message == "Playback access denied" {
					entry = e
				}
			}
			if entry == nil {
				t.Fatal("no denial logged")
			}
			want := map[string]any{"reason": tc.reason, "tenant_id": tenant, "internal_name": stream}
			if tc.kid != "" {
				want["kid"] = tc.kid
			}
			for k, v := range tc.fields {
				want[k] = v
			}
			for k, v := range want {
				got, ok := entry.Data[k]
				if !ok {
					t.Fatalf("denial log has no %s: %v", k, entry.Data)
				}
				if k == "seconds_past_expiry" {
					if late, isInt := got.(int64); !isInt || late < 299 || late > 310 {
						t.Fatalf("seconds_past_expiry = %v, want about 300", got)
					}
					continue
				}
				if fmt.Sprint(got) != fmt.Sprint(v) {
					t.Fatalf("denial log %s = %v, want %v", k, got, v)
				}
			}
			for _, k := range tc.without {
				if _, ok := entry.Data[k]; ok {
					t.Fatalf("denial log carries %s: %v", k, entry.Data)
				}
			}
			for k, v := range entry.Data {
				if s := fmt.Sprint(v); strings.Contains(s, tc.token) || (len(tc.token) > 20 && strings.Contains(s, tc.token[len(tc.token)-20:])) {
					t.Fatalf("denial log field %s carries token contents", k)
				}
			}
		})
	}
}

// The denial names the edge that asked and the policy that judged: the
// signed local authority at its version, or Commodore.
func TestPlaybackDenyLogNamesNodeAndPolicySource(t *testing.T) {
	for _, tc := range []struct {
		source  string
		version int64
	}{{PlaybackPolicySourceLocalAuthority, 7}, {PlaybackPolicySourceCommodore, 0}} {
		logger, hook := logtest.NewNullLogger()
		ctx := WithPlaybackPolicySource(WithPlaybackDenyNode(context.Background(), "edge-7"), tc.source, tc.version)
		viewer := &ipcpb.ViewerConnectTrigger{StreamName: "live+x", SessionId: "s", Connector: "HLS"}
		EvaluatePlaybackPolicyDetailed(ctx, logger, "live+x", viewer, &commodorepb.ResolvePlaybackPolicyResponse{Type: "jwt", TenantId: "tenant-x", JwtPolicy: &commodorepb.PlaybackJwtPolicy{}}, nil)
		entry := hook.LastEntry()
		if entry == nil || entry.Message != "Playback access denied" {
			t.Fatalf("%s: no denial logged", tc.source)
		}
		for k, v := range map[string]any{"node_id": "edge-7", "policy_source": tc.source, "policy_version": tc.version, "tenant_id": "tenant-x"} {
			if fmt.Sprint(entry.Data[k]) != fmt.Sprint(v) {
				t.Fatalf("%s: %s = %v, want %v (%v)", tc.source, k, entry.Data[k], v, entry.Data)
			}
		}
	}
}
