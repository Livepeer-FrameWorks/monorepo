package playbackgrant

import (
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Bounded reason labels of helmsman_playback_grant_refusals_total. The token
// and origin reasons use the names Foghorn's evaluator logs.
const (
	refusalReasonNoGrant            = "no-grant"
	refusalReasonGrantExpired       = "grant-expired"
	refusalReasonNewSessionsBlocked = "new-sessions-blocked"
	refusalReasonConnectedPolicy    = "connected-policy"
	refusalReasonRevoked            = "revoked"
	refusalReasonStopped            = "stopped"
	refusalReasonOther              = "other"
)

const (
	noGrantReason         = "no playback grant for this stream"
	grantExpiredReason    = "playback grant expired"
	connectedPolicyReason = "stream policy decides every new session in Foghorn"
	revokedReasonPrefix   = "playback authority revoked: "
	stoppedReasonPrefix   = "sessions stopped by Foghorn: "
)

var refusalReasonLabels = []string{
	refusalReasonNoGrant, refusalReasonGrantExpired, refusalReasonNewSessionsBlocked, refusalReasonConnectedPolicy,
	refusalReasonRevoked, refusalReasonStopped, refusalReasonOther,
	"origin-unobservable", "origin-missing", "origin-not-allowed", "missing-token", "no-active-keys",
	"jwt-not-a-jws", "jwt-missing-kid", "jwt-unknown-kid", "jwt-wrong-alg", "jwt-sig-fail", "jwt-missing-exp",
	"jwt-expired", "jwt-not-yet-valid", "jwt-aud-mismatch", "jwt-claim-mismatch", "jwt-bad-public-key", "jwt-verify-error",
}

var grantRefusals = func() *prometheus.CounterVec {
	vec := promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "helmsman",
		Name:      "playback_grant_refusals_total",
		Help:      "Viewer requests and sessions this edge refused on its playback grant, by reason.",
	}, []string{"reason"})
	for _, reason := range refusalReasonLabels {
		vec.WithLabelValues(reason).Add(0)
	}
	return vec
}()

// refusalReasonLabel maps a refusal reason to its bounded label.
func refusalReasonLabel(reason string) string {
	switch {
	case reason == noGrantReason:
		return refusalReasonNoGrant
	case reason == grantExpiredReason:
		return refusalReasonGrantExpired
	case reason == newSessionsBlockedReason:
		return refusalReasonNewSessionsBlocked
	case reason == connectedPolicyReason:
		return refusalReasonConnectedPolicy
	case strings.HasPrefix(reason, revokedReasonPrefix):
		return refusalReasonRevoked
	case strings.HasPrefix(reason, stoppedReasonPrefix):
		return refusalReasonStopped
	}
	for _, label := range refusalReasonLabels {
		if reason == label {
			return label
		}
	}
	return refusalReasonOther
}

func countRefusal(reason string) {
	grantRefusals.WithLabelValues(refusalReasonLabel(reason)).Inc()
}

// TokenKid returns the key ID in a viewer token's header, or "" when the
// token carries none. It reads the header only; the token is not verified.
func TokenKid(token string) string {
	kid, err := auth.ViewerJWTKid(token)
	if err != nil {
		return ""
	}
	return kid
}
