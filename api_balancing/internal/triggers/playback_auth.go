package triggers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/playbackdiag"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

const (
	// maxWebhookTimeoutMs caps the customer-supplied timeout server-side.
	maxWebhookTimeoutMs = 10000
	// defaultWebhookTimeoutMs is used when the policy doesn't specify one.
	defaultWebhookTimeoutMs = 5000
	// maxWebhookResponseBytes caps how much of the customer response we read
	// (we only need a status code + small reason field).
	maxWebhookResponseBytes = 4096
	viewerJWTSkewTolerance  = 60 * time.Second
)

// PlaybackDecision is the structured result of evaluating a playback policy
// against a viewer request. The live USER_NEW path collapses this to a
// "true"/"false" via MistDecision(); the dry-run TestPlaybackAccess RPC
// returns the full struct so operators can see why a token was accepted /
// denied without having to grep Foghorn logs.
//
// Field semantics:
//   - Allowed:          final allow/deny.
//   - PolicyType:       "public" | "jwt" | "webhook" | "" when the policy
//     was missing entirely (Reason explains).
//   - Reason:           short, stable token for the deny condition (mirrors
//     the values logged via logPlaybackDeny). Empty on allow.
//   - Detail:           free-form context for the operator (e.g. the wrapped
//     error string from auth.VerifyViewerJWT). May contain
//     customer-supplied data — never expose to other tenants.
//   - Kid:              JWT key identifier the token claimed (after parse,
//     before verify). Useful for "wrong key revoked" cases.
//   - ClaimsJSON:       JSON-encoded claims map when the JWT parsed
//     successfully (verified or not). Empty for non-JWT
//     policies. Helpful for "token has wrong aud" debugging.
//   - WebhookStatus:    HTTP status returned by the customer webhook
//     (0 if we never made the call — e.g. URL-empty deny).
//   - WebhookLatencyMs: end-to-end RTT for the webhook call (0 if no call).
type PlaybackDecision struct {
	Allowed          bool   `json:"allowed"`
	PolicyType       string `json:"policy_type,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Detail           string `json:"detail,omitempty"`
	Kid              string `json:"kid,omitempty"`
	ClaimsJSON       string `json:"claims_json,omitempty"`
	WebhookStatus    int    `json:"webhook_status,omitempty"`
	WebhookLatencyMs int    `json:"webhook_latency_ms,omitempty"`
}

// MistDecision returns the "true"/"false" string MistServer expects from the
// USER_NEW trigger response. Nil decisions deny by default.
func (d *PlaybackDecision) MistDecision() string {
	if d == nil || !d.Allowed {
		return "false"
	}
	return "true"
}

// allowDecision is a small helper for the success path; Reason stays empty.
func allowDecision(policyType string) *PlaybackDecision {
	return &PlaybackDecision{Allowed: true, PolicyType: policyType}
}

func denyDecision(policyType, reason, detail string) *PlaybackDecision {
	return &PlaybackDecision{
		Allowed:    false,
		PolicyType: policyType,
		Reason:     reason,
		Detail:     detail,
	}
}

// enforcePlaybackPolicy is the policy-decision routine called from
// handleUserNew. Returns ("true", _) to allow MistServer to start the
// session, or ("false", _) to deny. Internally it computes a structured
// PlaybackDecision; only the Mist string is returned to the trigger response.
//
// Decision matrix:
//  1. Known public marker → allow without fetching full policy.
//  2. Known protected or unknown marker → fetch full policy.
//  3. Policy fetch error while protected/unknown → deny.
//  4. type=jwt → JWS structural check, ES256 verify, claim/aud check.
//  5. type=webhook → SSRF-guarded HMAC-signed POST to customer URL.
//
// Every deny returns a distinct log reason. Operators need this to
// distinguish "customer-misconfigured" from "actual attack" from
// "infrastructure error."
func (p *Processor) enforcePlaybackPolicy(ctx context.Context, internalName string, marker streamContext, userNew *ipcpb.ViewerConnectTrigger) (string, error) {
	// The platform blocklist applies to every stream, public ones included,
	// so it runs before any policy can admit the viewer.
	if p.RefuseBlockedReferrer(ctx, internalName, marker.TenantID, userNew) {
		return "false", nil
	}
	// A grant names one stored artifact; a live stream has no artifact hash.
	if marker.ArtifactHash != "" && marker.ArtifactHash == internalName &&
		OperatorViewerGrantAllows(p.logger, mist.ViewerJWT(userNew.GetRequestUrl(), userNew.GetViewerToken()), marker.ArtifactHash, userNew.GetSessionId()) {
		return "true", nil
	}
	// A marked signed authority is the local source of truth. Consult it before
	// the connected-mode marker cache: that cache may still describe a stream as
	// public after a tombstone, tenant denial, policy replacement, or hard expiry.
	if local, found, err := p.resolveReadyLocalPlayback(ctx, internalName, false); found {
		localCtx := WithPlaybackPolicySource(ctx, PlaybackPolicySourceLocalAuthority, local.object.Version)
		if local.object.Authority != nil {
			localCtx = withPlaybackDenyScope(localCtx, func(s *playbackDenyScope) { s.tenantID = local.object.Authority.GetTenantId() })
		}
		if err != nil {
			if IsLocalAuthorityDenied(err) || errors.Is(err, errLocalAuthorityExpired) {
				p.logPlaybackDeny(localCtx, internalName, userNew, "local-authority-denied", err.Error())
				return "false", nil
			}
			p.logger.WithError(err).WithField("internal_name", internalName).Warn("Local playback authority unavailable; using connected evaluator")
		}
		if local.target != nil {
			if policy, ok := p.localPlaybackPolicyForSnapshot(local.object); ok {
				return p.evaluatePlaybackPolicyDetailed(localCtx, internalName, userNew, policy, p.signingKeyUse).MistDecision(), nil
			}
			p.logPlaybackDeny(localCtx, internalName, userNew, "local-policy-secret-unavailable", "marked local authority is not locally evaluable")
			return "false", nil
		}
	}
	if marker.RequiresAuthKnown && !marker.RequiresAuth {
		return "true", nil
	}
	if p.commodoreClient == nil {
		p.logPlaybackDeny(ctx, internalName, userNew, "policy-marker-unknown", "commodore client not configured")
		return "false", nil
	}

	ctx = WithPlaybackPolicySource(ctx, PlaybackPolicySourceCommodore, 0)
	policyInternalName := control.DVRChapterPolicyInternalName(ctx, internalName)
	policy, err := p.commodoreClient.ResolvePlaybackPolicyByInternalName(ctx, policyInternalName)
	if err != nil {
		// The policy the edge's grant carries decides a session whose policy
		// Foghorn could not read.
		if controlPlaneFault(err) {
			return "", undecidedViewer("resolve playback policy", err)
		}
		reason := "policy-fetch-failed"
		if !marker.RequiresAuthKnown {
			reason = "policy-marker-unknown"
		}
		p.logPlaybackDeny(ctx, internalName, userNew, reason, err.Error())
		return "false", nil
	}

	d := p.evaluatePlaybackPolicyDetailed(ctx, internalName, userNew, policy, p.commodoreClient)
	return d.MistDecision(), nil
}

// RefuseBlockedReferrer reports whether the viewer's Referer or Origin host is
// a blocklisted referrer host, and logs and counts the refusal. The HTTP
// resolve path refuses through it too, so a blocked referrer is not handed an
// endpoint that USER_NEW would refuse.
func (p *Processor) RefuseBlockedReferrer(ctx context.Context, internalName, tenantID string, userNew *ipcpb.ViewerConnectTrigger) bool {
	entryID, blocked := p.blocklist.BlockedReferrer(userNew.GetOrigin(), userNew.GetReferer())
	if !blocked {
		return false
	}
	ctx = withPlaybackDenyScope(ctx, func(s *playbackDenyScope) {
		if s.tenantID == "" {
			s.tenantID = tenantID
		}
	})
	p.logPlaybackDeny(ctx, internalName, userNew, "referrer-blocked", "blocklist entry "+entryID)
	abuse.RecordBlocklistRefusal(tenantID)
	return true
}

// SigningKeyUseRecorder records successful viewer-token verification for key audit metadata.
type SigningKeyUseRecorder interface {
	RecordSigningKeyUse(ctx context.Context, tenantID, kid string) error
}

type nonBlockingSigningKeyUseRecorder interface {
	SigningKeyUseRecorder
	SigningKeyUseIsNonBlocking()
}

// EvaluatePlaybackPolicy applies a resolved playback policy to a viewer
// request. USER_NEW and resolve-time checks share this routine so protected
// playback denies before URL disclosure and again before media delivery.
//
// Returns the "true"/"false" Mist string. Callers that need diagnostic detail
// should use EvaluatePlaybackPolicyDetailed.
func EvaluatePlaybackPolicy(ctx context.Context, logger logging.Logger, internalName string, userNew *ipcpb.ViewerConnectTrigger, policy *commodorepb.ResolvePlaybackPolicyResponse) string {
	return EvaluatePlaybackPolicyDetailed(ctx, logger, internalName, userNew, policy, nil).MistDecision()
}

// EvaluatePlaybackPolicyWithRecorder applies a resolved policy and records successful JWT key use.
func EvaluatePlaybackPolicyWithRecorder(ctx context.Context, logger logging.Logger, internalName string, userNew *ipcpb.ViewerConnectTrigger, policy *commodorepb.ResolvePlaybackPolicyResponse, recorder SigningKeyUseRecorder) string {
	return EvaluatePlaybackPolicyDetailed(ctx, logger, internalName, userNew, policy, recorder).MistDecision()
}

// EvaluatePlaybackPolicyDetailed returns the full PlaybackDecision, including
// deny reason, JWT key id, diagnostic claims, webhook status, and webhook
// latency.
//
// Webhook policies make a real outbound HTTP request. Callers must validate
// tenant ownership of the target before invoking this routine.
func EvaluatePlaybackPolicyDetailed(ctx context.Context, logger logging.Logger, internalName string, userNew *ipcpb.ViewerConnectTrigger, policy *commodorepb.ResolvePlaybackPolicyResponse, recorder SigningKeyUseRecorder) *PlaybackDecision {
	p := &Processor{logger: logger}
	return p.evaluatePlaybackPolicyDetailed(ctx, internalName, userNew, policy, recorder)
}

func (p *Processor) evaluatePlaybackPolicyDetailed(ctx context.Context, internalName string, userNew *ipcpb.ViewerConnectTrigger, policy *commodorepb.ResolvePlaybackPolicyResponse, recorder SigningKeyUseRecorder) *PlaybackDecision {
	if policy == nil {
		p.logPlaybackDeny(ctx, internalName, userNew, "policy-empty", "")
		return denyDecision("", "policy-empty", "")
	}
	ctx = withPlaybackDenyScope(ctx, func(s *playbackDenyScope) {
		if tenantID := policy.GetTenantId(); tenantID != "" {
			s.tenantID = tenantID
		}
	})
	policyType := strings.ToLower(policy.GetType())
	if policyType != "public" {
		if d := p.checkPlaybackOrigin(ctx, internalName, userNew, policyType, policy.GetAllowedOrigins()); d != nil {
			return d
		}
	}
	switch policyType {
	case "public":
		return allowDecision("public")
	case "jwt":
		return p.enforceJWTPolicy(ctx, internalName, userNew, policy.GetTenantId(), policy.GetJwtPolicy(), recorder)
	case "webhook":
		return p.enforceWebhookPolicy(ctx, internalName, userNew, policy.GetWebhookPolicy())
	default:
		p.logPlaybackDeny(ctx, internalName, userNew, "policy-unknown-type", policy.GetType())
		return denyDecision(policy.GetType(), "policy-unknown-type", policy.GetType())
	}
}

func (p *Processor) enforceJWTPolicy(ctx context.Context, internalName string, userNew *ipcpb.ViewerConnectTrigger, tenantID string, policy *commodorepb.PlaybackJwtPolicy, recorder SigningKeyUseRecorder) *PlaybackDecision {
	if policy == nil {
		p.logPlaybackDeny(ctx, internalName, userNew, "policy-jwt-empty", "")
		return denyDecision("jwt", "policy-jwt-empty", "")
	}
	// The JWT travels as fwjwt on the session's first request URL, which USER_NEW reports;
	// a direct request's own jwt is the token Mist reports.
	token := mist.ViewerJWT(userNew.GetRequestUrl(), userNew.GetViewerToken())
	if token == "" {
		p.logPlaybackDeny(ctx, internalName, userNew, "missing-token", "")
		return denyDecision("jwt", "missing-token", "")
	}

	// Capture kid + claims early so the operator sees them even when verify fails.
	// kid extraction parses the JOSE header without verifying the signature; it's
	// safe to surface even on deny — an attacker controlling a token can pick any
	// kid string anyway. Errors here just leave kid empty for the diagnostic
	// surface; the verify path below is the actual auth gate.
	kid, kidErr := auth.ViewerJWTKid(token)
	if kidErr != nil {
		kid = ""
	}

	// Convert proto active keys to verifier keys.
	activeKeys := policy.GetActiveKeys()
	keys := make([]auth.SigningKey, 0, len(activeKeys))
	for _, k := range activeKeys {
		keys = append(keys, auth.SigningKey{Kid: k.GetKid(), PublicKeyPEM: k.GetPublicKeyPem()})
	}
	if len(keys) == 0 {
		p.logPlaybackDeny(ctx, internalName, userNew, "no-active-keys", "", playbackDenyFacts{kid: kid})
		return &PlaybackDecision{PolicyType: "jwt", Reason: "no-active-keys", Kid: kid}
	}

	opts := auth.VerifyOptions{
		AllowedKids:      policy.GetAllowedKids(),
		RequiredAudience: policy.GetRequiredAudience(),
		RequiredClaims:   policy.GetRequiredClaimsJson(),
		SkewTolerance:    viewerJWTSkewTolerance,
	}

	claims, err := auth.VerifyViewerJWT(token, keys, opts)
	if err != nil {
		reason := jwtDenyReason(err)
		p.logPlaybackDeny(ctx, internalName, userNew, reason, err.Error(), jwtDenyFacts(kid, err, time.Now()))
		// VerifyViewerJWT returns nil claims on audience/required-claim
		// mismatch (and on every other deny path). For operator diagnostics
		// we fall back to an unverified parse so the test panel can show
		// the operator the aud / required-claim values the token actually
		// carried — these claims are NOT trusted and must never feed an
		// access decision; they exist purely for the deny-explanation UX.
		out := marshalClaims(claims)
		if out == "" {
			if unverified, uerr := auth.ViewerJWTClaimsUnverified(token); uerr == nil {
				out = marshalClaims(unverified)
			}
		}
		return &PlaybackDecision{
			PolicyType: "jwt",
			Reason:     reason,
			Detail:     err.Error(),
			Kid:        kid,
			ClaimsJSON: out,
		}
	}
	p.recordSigningKeyUse(ctx, recorder, tenantID, kid)
	return &PlaybackDecision{
		Allowed:    true,
		PolicyType: "jwt",
		Kid:        kid,
		ClaimsJSON: marshalClaims(claims),
	}
}

func marshalClaims(claims any) string {
	if claims == nil {
		return ""
	}
	buf, err := json.Marshal(claims)
	if err != nil {
		return ""
	}
	return string(buf)
}

func (p *Processor) recordSigningKeyUse(ctx context.Context, recorder SigningKeyUseRecorder, tenantID, kid string) {
	if recorder == nil || tenantID == "" || kid == "" {
		return
	}
	if _, nonBlocking := recorder.(nonBlockingSigningKeyUseRecorder); nonBlocking {
		err := recorder.RecordSigningKeyUse(ctx, tenantID, kid)
		if err != nil && p.logger != nil {
			p.logger.WithError(err).WithFields(logging.Fields{"tenant_id": tenantID, "kid": kid}).Warn("enqueue local signing key use failed")
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := recorder.RecordSigningKeyUse(ctx, tenantID, kid); err != nil && p.logger != nil {
			p.logger.WithError(err).WithFields(logging.Fields{
				"tenant_id": tenantID,
				"kid":       kid,
			}).Debug("record signing key use failed")
		}
	}()
}

func jwtDenyReason(err error) string {
	switch {
	case errors.Is(err, auth.ErrTokenNotJWS):
		return "jwt-not-a-jws"
	case errors.Is(err, auth.ErrMissingKid):
		return "jwt-missing-kid"
	case errors.Is(err, auth.ErrUnknownKid):
		return "jwt-unknown-kid"
	case errors.Is(err, auth.ErrWrongAlgorithm):
		return "jwt-wrong-alg"
	case errors.Is(err, auth.ErrSignatureFailed):
		return "jwt-sig-fail"
	case errors.Is(err, auth.ErrMissingExpiration):
		return "jwt-missing-exp"
	case errors.Is(err, auth.ErrTokenExpired):
		return "jwt-expired"
	case errors.Is(err, auth.ErrTokenNotYetValid):
		return "jwt-not-yet-valid"
	case errors.Is(err, auth.ErrAudienceMismatch):
		return "jwt-aud-mismatch"
	case errors.Is(err, auth.ErrRequiredClaimMiss):
		return "jwt-claim-mismatch"
	case errors.Is(err, auth.ErrInvalidPublicKey):
		return "jwt-bad-public-key"
	}
	return "jwt-verify-error"
}

// CheckPlaybackOrigin applies a policy's allowed origins to a viewer and
// returns the deny decision, or nil when the origin rule admits the viewer.
// It runs before the credential check, so a disallowed embed never reaches
// the tenant's webhook.
func CheckPlaybackOrigin(logger logging.Logger, internalName string, userNew *ipcpb.ViewerConnectTrigger, policy *commodorepb.ResolvePlaybackPolicyResponse) *PlaybackDecision {
	policyType := strings.ToLower(policy.GetType())
	if policyType == "public" {
		return nil
	}
	p := &Processor{logger: logger}
	ctx := withPlaybackDenyScope(context.Background(), func(s *playbackDenyScope) { s.tenantID = policy.GetTenantId() })
	return p.checkPlaybackOrigin(ctx, internalName, userNew, policyType, policy.GetAllowedOrigins())
}

// checkPlaybackOrigin fails closed when the policy restricts origins: a viewer
// whose request headers were observed must present a listed origin (or the
// list must hold "*"), and a media session whose headers could not be
// observed, such as one reported by a MistServer build that predates origin
// reporting, is denied rather than let through unchecked. A resolve request
// without browser headers is a server-side call; it is not origin-checked,
// because the media session it leads to carries the viewer's own headers and
// is checked then.
func (p *Processor) checkPlaybackOrigin(ctx context.Context, internalName string, userNew *ipcpb.ViewerConnectTrigger, policyType string, allowed []string) *PlaybackDecision {
	if len(allowed) == 0 || slices.Contains(allowed, auth.AnyOrigin) {
		return nil
	}
	if userNew.Origin == nil && userNew.Referer == nil {
		if isResolveConnector(userNew.GetConnector()) {
			return nil
		}
		p.logPlaybackDeny(ctx, internalName, userNew, "origin-unobservable", "")
		return denyDecision(policyType, "origin-unobservable", "")
	}
	origin := auth.RequestOrigin(userNew.GetOrigin(), userNew.GetReferer())
	if origin == "" {
		p.logPlaybackDeny(ctx, internalName, userNew, "origin-missing", "")
		return denyDecision(policyType, "origin-missing", "")
	}
	if !auth.OriginAllowed(allowed, origin) {
		// The log names only the origin's host; the decision keeps the full
		// origin for the tenant's own access test.
		p.logPlaybackDeny(ctx, internalName, userNew, "origin-not-allowed", "", playbackDenyFacts{originHost: originHost(origin)})
		return denyDecision(policyType, "origin-not-allowed", origin)
	}
	return nil
}

// Connectors of the synthetic viewer a resolve request is evaluated as.
const (
	ResolveConnector     = "resolve"
	ResolveHTTPConnector = "resolve-http"
)

func isResolveConnector(connector string) bool {
	return connector == ResolveConnector || connector == ResolveHTTPConnector
}

// ResolveViewerTrigger returns the synthetic viewer a resolve request is
// evaluated as by playback policy: its viewer IP, token, Origin, Referer and
// User-Agent under connector.
func ResolveViewerTrigger(req *sharedpb.ViewerEndpointRequest, internalName, connector string) *ipcpb.ViewerConnectTrigger {
	viewer := &ipcpb.ViewerConnectTrigger{
		StreamName: internalName, SessionId: "resolve:" + req.GetContentId(), Host: req.GetViewerIp(),
		RequestUrl: "viewer://" + req.GetContentId(), ViewerToken: req.GetViewerToken(), Connector: connector,
	}
	viewer.Origin, viewer.Referer = ResolveViewerHeaders(req.GetViewerOrigin(), req.GetViewerReferer())
	// A caller that did not receive the viewer's own request reports no
	// User-Agent, and the viewer's stays unknown.
	if req.ViewerUserAgent != nil {
		userAgent := mist.ViewerUserAgent(req.GetViewerUserAgent())
		viewer.UserAgent = &userAgent
	}
	return viewer
}

// ResolveViewerHeaders returns the Origin and Referer of a resolve request for
// the synthetic viewer's origin fields: both nil when the request carried
// neither (a server-side call), else both set.
func ResolveViewerHeaders(origin, referer string) (*string, *string) {
	origin, referer = strings.TrimSpace(origin), strings.TrimSpace(referer)
	if origin == "" && referer == "" {
		return nil, nil
	}
	return &origin, &referer
}

// sanitizeViewerHeaders reduces an admitted viewer's Origin and Referer to
// scheme, host and path and bounds its User-Agent before the trigger leaves
// Foghorn for analytics. Playback policy has already read the full values;
// query strings and fragments can carry tokens and are not forwarded.
func sanitizeViewerHeaders(userNew *ipcpb.ViewerConnectTrigger) {
	if userNew == nil {
		return
	}
	if userNew.Origin != nil {
		origin := mist.SanitizedViewerURL(userNew.GetOrigin())
		userNew.Origin = &origin
	}
	if userNew.Referer != nil {
		referer := mist.SanitizedViewerURL(userNew.GetReferer())
		userNew.Referer = &referer
	}
	if userNew.UserAgent != nil {
		userAgent := mist.ViewerUserAgent(userNew.GetUserAgent())
		userNew.UserAgent = &userAgent
	}
}

// playbackWebhookRequestKey is the decision cache key of a viewer request to
// the webhook policy, for the session id given. The stream is keyed by its
// internal name: PLAY_REWRITE reports the name Foghorn resolved, and the
// USER_NEW of the same play the runtime name Foghorn answered with.
func playbackWebhookRequestKey(tenantID, internalName string, policy *commodorepb.PlaybackWebhookPolicy, viewer *ipcpb.ViewerConnectTrigger, sessionID string) string {
	return playbackWebhookDecisionKey(tenantID, internalName,
		policy.GetUrl(), policy.GetSecretPt(), policy.GetContextJson(),
		mist.ExtractInternalName(viewer.GetStreamName()), sessionID, viewer.GetHost(), control.RedactSourcePullCredential(viewer.GetRequestUrl()),
		mist.ViewerJWT(viewer.GetRequestUrl(), viewer.GetViewerToken()),
		viewer.GetConnector(), viewer.GetOrigin(), viewer.GetReferer(),
		strconv.FormatBool(viewer.UserAgent != nil), viewer.GetUserAgent())
}

// enforceWebhookPolicy POSTs to the customer URL with an HMAC-signed body.
// Any 2xx allows; everything else (403, redirects, other 4xx, 5xx, timeout,
// network error, blocked SSRF target) denies.
func (p *Processor) enforceWebhookPolicy(ctx context.Context, internalName string, userNew *ipcpb.ViewerConnectTrigger, policy *commodorepb.PlaybackWebhookPolicy) *PlaybackDecision {
	if policy == nil || policy.GetUrl() == "" {
		p.logPlaybackDeny(ctx, internalName, userNew, "webhook-no-url", "")
		return denyDecision("webhook", "webhook-no-url", "")
	}
	timeoutMs := int(policy.GetTimeoutMs())
	if timeoutMs <= 0 {
		timeoutMs = defaultWebhookTimeoutMs
	}
	if timeoutMs > maxWebhookTimeoutMs {
		timeoutMs = maxWebhookTimeoutMs
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond

	// The endpoint is tenant-controlled. A source pull that failed admission
	// is evaluated here as a viewer, so its request URL can still carry the
	// platform's per-attempt source credential; that never leaves with it.
	requestURL := control.RedactSourcePullCredential(userNew.GetRequestUrl())
	viewerToken := mist.ViewerJWT(userNew.GetRequestUrl(), userNew.GetViewerToken())

	requestKey := func(sessionID string) string {
		return playbackWebhookRequestKey(playbackDenyScopeFrom(ctx).tenantID, internalName, policy, userNew, sessionID)
	}
	var decisionKey, lookupKey string
	if p.webhookDecisions != nil && playbackWebhookDecisionReuse(ctx) {
		decisionKey = requestKey(userNew.GetSessionId())
		lookupKey = decisionKey
	} else if p.webhookDecisions != nil && playbackWebhookPlayDecision(ctx) {
		// The play's PLAY_REWRITE carried no session id.
		lookupKey = requestKey("")
	}
	if lookupKey != "" {
		if cached, ok := p.webhookDecisions.get(lookupKey); ok {
			// WebhookLatencyMs stays 0: no call was made for this request.
			d := &PlaybackDecision{PolicyType: "webhook", Allowed: cached.allowed, Reason: cached.reason, WebhookStatus: cached.status}
			if !d.Allowed {
				p.logPlaybackDeny(ctx, internalName, userNew, d.Reason, "")
			}
			return d
		}
	}

	// Build outbound payload. Customer signs against this exact body.
	payload := map[string]any{
		"streamName":  userNew.GetStreamName(),
		"sessionId":   userNew.GetSessionId(),
		"viewerIp":    userNew.GetHost(),
		"requestUrl":  requestURL,
		"viewerToken": viewerToken,
		"connector":   userNew.GetConnector(),
		"origin":      userNew.GetOrigin(),
		"referer":     userNew.GetReferer(),
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}
	// userAgent is present only when the trigger reported one, so a customer
	// can tell a viewer that sent no User-Agent from a request that carries
	// none (an edge whose Mist predates USER_NEW line 10 or PLAY_REWRITE
	// line 8, or a resolve whose caller did not receive the viewer's request).
	if userNew.UserAgent != nil {
		payload["userAgent"] = userNew.GetUserAgent()
	}
	// context is the tenant's own JSON object; Commodore validated it as one.
	if contextJSON := policy.GetContextJson(); contextJSON != "" {
		payload["context"] = json.RawMessage(contextJSON)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		p.logPlaybackDeny(ctx, internalName, userNew, "webhook-encode-payload", err.Error())
		return denyDecision("webhook", "webhook-encode-payload", err.Error())
	}

	mac := hmac.New(sha256.New, []byte(policy.GetSecretPt()))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))

	destinations := playbackWebhookDestinationPolicy()
	if p.playbackWebhookDestinations != nil {
		destinations = *p.playbackWebhookDestinations
	}
	if blocked := playbackWebhookBlockedHost.Load(); blocked != nil {
		destinations.BlockedHost = *blocked
	}
	httpClient := newPlaybackWebhookClient(timeout, destinations)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, policy.GetUrl(), bytes.NewReader(body))
	if err != nil {
		p.logPlaybackDeny(ctx, internalName, userNew, "webhook-build-request", err.Error())
		return denyDecision("webhook", "webhook-build-request", err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Frameworks-Signature", "sha256="+sig)
	req.Header.Set("User-Agent", "FrameWorks-PlaybackPolicy/1.0")

	start := time.Now()
	resp, err := httpClient.Do(req)
	latencyMs := webhookLatencyMillis(time.Since(start))
	if err != nil {
		// Distinguish SSRF blocks from network errors so operators can tell
		// "customer misconfigured a private-IP webhook" from "their server
		// timed out."
		reason := "webhook-network"
		switch restream.RequestErrorClass(err) {
		case restream.RequestErrorBlocked:
			reason = "webhook-blocked-ssrf"
		case restream.RequestErrorTimeout:
			reason = "webhook-timeout"
		}
		// The log keeps the error; the tenant's access tester gets the
		// description, which names no address the platform dialed.
		p.logPlaybackDeny(ctx, internalName, userNew, reason, err.Error())
		return &PlaybackDecision{
			PolicyType:       "webhook",
			Reason:           reason,
			Detail:           restream.RequestErrorText(err),
			WebhookLatencyMs: latencyMs,
		}
	}
	// Bound the body read so a malicious customer can't tarpit Foghorn.
	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookResponseBytes)); copyErr != nil {
		// Best-effort drain; the status code drives the decision.
		p.logger.WithError(copyErr).Debug("webhook response body drain errored")
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		p.logger.WithError(closeErr).Debug("webhook response body close errored")
	}

	d := &PlaybackDecision{
		PolicyType:       "webhook",
		WebhookStatus:    resp.StatusCode,
		WebhookLatencyMs: latencyMs,
	}
	// Only the customer's own answer is reused: a 2xx allow or a 403 deny.
	// Other statuses and failures are re-asked on the next request.
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		d.Allowed = true
		if decisionKey != "" {
			p.webhookDecisions.put(decisionKey, playbackWebhookDecision{allowed: true, status: resp.StatusCode})
		}
		return d
	case resp.StatusCode == http.StatusForbidden:
		p.logPlaybackDeny(ctx, internalName, userNew, "webhook-deny-403", "")
		d.Reason = "webhook-deny-403"
		if decisionKey != "" {
			p.webhookDecisions.put(decisionKey, playbackWebhookDecision{status: resp.StatusCode, reason: d.Reason})
		}
		return d
	default:
		reason := "webhook-error-status"
		p.logPlaybackDeny(ctx, internalName, userNew, reason, fmt.Sprintf("%d", resp.StatusCode))
		d.Reason = reason
		d.Detail = fmt.Sprintf("%d", resp.StatusCode)
		return d
	}
}

func (p *Processor) logPlaybackDeny(ctx context.Context, internalName string, userNew *ipcpb.ViewerConnectTrigger, reason, detail string, extra ...playbackDenyFacts) {
	if p.metrics != nil {
		if p.metrics.PlaybackDenyTotal != nil {
			p.metrics.PlaybackDenyTotal.WithLabelValues(reason).Inc()
		}
		if p.metrics.PlaybackWebhookErrors != nil {
			if class, ok := strings.CutPrefix(reason, "webhook-"); ok {
				p.metrics.PlaybackWebhookErrors.WithLabelValues(class).Inc()
			}
		}
	}
	scope := playbackDenyScopeFrom(ctx)
	nodeID := scope.nodeID
	if nodeID == "" {
		nodeID = userNew.GetNodeId()
	}
	// Only a real viewer's denial is counted: enforcement and resolve paths
	// name their policy source; the tenant's own access test does not.
	if scope.policySource != "" {
		kid := ""
		for _, facts := range extra {
			if facts.kid != "" {
				kid = facts.kid
			}
		}
		playbackDenials.Record(playbackdiag.Outcome{Stream: internalName, Node: nodeID, Kind: playbackdiag.KindDenial, Reason: reason, Kid: kid, At: time.Now()})
	}
	if p.logger == nil {
		return
	}
	fields := logging.Fields{
		"reason":        reason,
		"internal_name": internalName,
		"session_id":    userNew.GetSessionId(),
		"connector":     userNew.GetConnector(),
		"viewer_ip":     userNew.GetHost(),
	}
	if detail != "" {
		fields["detail"] = detail
	}
	for key, value := range map[string]string{"node_id": nodeID, "tenant_id": scope.tenantID, "policy_source": scope.policySource} {
		if value != "" {
			fields[key] = value
		}
	}
	if scope.policySource != "" {
		fields["policy_version"] = scope.policyVersion
	}
	for _, facts := range extra {
		if facts.kid != "" {
			fields["kid"] = facts.kid
		}
		if facts.kidCause != "" {
			fields["kid_cause"] = facts.kidCause
		}
		if facts.secondsPastExpiry != nil {
			fields["seconds_past_expiry"] = *facts.secondsPastExpiry
		}
		if facts.originHost != "" {
			fields["origin_host"] = facts.originHost
		}
	}
	p.logger.WithFields(fields).Info("Playback access denied")
}

// ----------------------------------------------------------------------------
// Webhook HTTP client
// ----------------------------------------------------------------------------

// webhookLatencyMillis rounds a webhook call's duration up to whole
// milliseconds: a reported 0 means no call was made, so a call that happened
// always reports at least 1.
func webhookLatencyMillis(elapsed time.Duration) int {
	return int((elapsed + time.Millisecond - 1) / time.Millisecond)
}

// playbackWebhookAllowPrivate is the process-wide
// PLAYBACK_WEBHOOK_ALLOW_PRIVATE_DESTINATIONS setting. It is package state
// because every evaluator, including the stateless EvaluatePlaybackPolicy*
// entry points, must dial with the same policy Commodore validated against.
var playbackWebhookAllowPrivate atomic.Bool

// SetPlaybackWebhookAllowPrivateDestinations applies the operator setting
// that lets playback-auth webhooks reach private receivers on an isolated
// cluster. Foghorn calls it once at startup.
func SetPlaybackWebhookAllowPrivateDestinations(allow bool) {
	playbackWebhookAllowPrivate.Store(allow)
}

// playbackWebhookBlockedHost answers from the in-memory platform blocklist. It
// is package state for the same reason as playbackWebhookAllowPrivate.
var playbackWebhookBlockedHost atomic.Pointer[func(host string) bool]

// SetPlaybackWebhookBlockedHost installs the check that refuses playback-auth
// webhooks on blocklisted hosts. Foghorn calls it once at startup.
func SetPlaybackWebhookBlockedHost(blocked func(host string) bool) {
	playbackWebhookBlockedHost.Store(&blocked)
}

// playbackWebhookDestinationPolicy returns the addresses a playback-auth
// webhook may connect to: public ones, plus private ones when the operator
// allows them. Loopback, link-local, and cloud metadata stay blocked.
func playbackWebhookDestinationPolicy() restream.DestinationPolicy {
	return restream.WebhookDestinationPolicy(playbackWebhookAllowPrivate.Load())
}

// newPlaybackWebhookClient returns the client for one playback-auth webhook
// call. The destination policy runs in the dialer's Control hook on the
// address actually being connected, after DNS resolution, so a name that
// passed Commodore's save-time check and now resolves to a forbidden address
// (DNS rebinding) is refused. There is no proxy, no connection reuse (every
// call resolves and dials afresh), and redirects are returned rather than
// followed, because a redirect target is a new destination.
func newPlaybackWebhookClient(timeout time.Duration, policy restream.DestinationPolicy) *http.Client {
	return policy.HTTPClient(restream.ClientOptions{Timeout: timeout})
}
