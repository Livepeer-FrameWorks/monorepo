package triggers

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"frameworks/api_balancing/internal/playbackdiag"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
)

// playbackDenials counts viewer denials for `cluster diagnose playback`;
// tests replace it.
var playbackDenials = playbackdiag.Default

// Policy sources named in a viewer denial: the cell's signed local authority,
// or the policy read from Commodore.
const (
	PlaybackPolicySourceLocalAuthority = "local_authority"
	PlaybackPolicySourceCommodore      = "commodore"
)

// playbackDenyScope is what a viewer denial log knows about the request
// beyond the trigger: the edge that asked, the stream's tenant, and which
// policy judged it. It travels on the evaluation's context.
type playbackDenyScope struct {
	nodeID        string
	tenantID      string
	policySource  string
	policyVersion int64
}

type playbackDenyScopeKey struct{}

func playbackDenyScopeFrom(ctx context.Context) playbackDenyScope {
	if ctx == nil {
		return playbackDenyScope{}
	}
	scope, _ := ctx.Value(playbackDenyScopeKey{}).(playbackDenyScope) //nolint:errcheck // absent scope is the zero scope
	return scope
}

// withPlaybackDenyScope returns ctx with the scope update applied on top of
// what ctx already carries.
func withPlaybackDenyScope(ctx context.Context, update func(*playbackDenyScope)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	scope := playbackDenyScopeFrom(ctx)
	update(&scope)
	return context.WithValue(ctx, playbackDenyScopeKey{}, scope)
}

// WithPlaybackDenyNode names the edge whose viewer the evaluation judges.
func WithPlaybackDenyNode(ctx context.Context, nodeID string) context.Context {
	return withPlaybackDenyScope(ctx, func(s *playbackDenyScope) { s.nodeID = nodeID })
}

// WithPlaybackPolicySource names the policy an evaluation runs on: the signed
// local authority at a version, or Commodore's answer (version 0).
func WithPlaybackPolicySource(ctx context.Context, source string, version int64) context.Context {
	return withPlaybackDenyScope(ctx, func(s *playbackDenyScope) {
		s.policySource, s.policyVersion = source, version
	})
}

// playbackDenyFacts are per-denial facts of the credential or origin. None of
// them is token contents: the key ID is a header the token's issuer chose,
// the expiry lateness is a number, and an origin is reduced to its host.
type playbackDenyFacts struct {
	kid               string
	kidCause          string
	secondsPastExpiry *int64
	originHost        string
}

// jwtDenyFacts derives the facts of a failed token verification at now.
func jwtDenyFacts(kid string, err error, now time.Time) playbackDenyFacts {
	facts := playbackDenyFacts{kid: kid}
	switch {
	case errors.Is(err, auth.ErrKidNotAllowed):
		facts.kidCause = "not_allowed"
	case errors.Is(err, auth.ErrKidNotActive):
		facts.kidCause = "not_active"
	}
	var expired *auth.TokenExpiredError
	if errors.As(err, &expired) {
		late := int64(now.Sub(expired.ExpiredAt) / time.Second)
		facts.secondsPastExpiry = &late
	}
	return facts
}

// originHost returns only the host of an Origin or Referer value.
func originHost(origin string) string {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}
