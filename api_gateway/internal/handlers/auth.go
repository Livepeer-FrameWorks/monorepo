package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"frameworks/api_gateway/internal/attribution"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	refreshTokenCookie = auth.RefreshTokenCookie
	accessTokenCookie  = auth.AccessTokenCookie
	tenantIDCookie     = "tenant_id"
	// sessionConflictCookie marks a browser whose deeper-path refresh cookies
	// were already expired and still sends several.
	sessionConflictCookie = "__Host-session_conflict"
	refreshTokenMaxAge    = 30 * 24 * 60 * 60 // 30 days in seconds
	accessTokenMaxAge     = 15 * 60           // 15 minutes in seconds (matches JWT expiry)
)

var (
	walletLoginAllowedErrors   = []string{"signature", "expired"}
	registerAllowedErrors      = []string{"user limit", "bot verification", "disposable email", "valid email address", "terms of service", "names can have at most"}
	verifyEmailAllowedErrors   = []string{"invalid or expired", "already verified"}
	resetPasswordAllowedErrors = []string{"invalid or expired", "password too weak"}
)

const emailNotVerifiedErrorCode = "EMAIL_NOT_VERIFIED"

// handleRefusal answers a sign-up or sign-in that was refused by an operator's
// block or because the proven account is suspended or deactivated, and reports
// whether err was one.
func handleRefusal(c *gin.Context, err error, httpStatus int) bool {
	code, notice, refused := grpcutil.PublicRefusal(err)
	if !refused {
		return false
	}
	c.JSON(httpStatus, notice.AddTo(gin.H{"error": notice.Message, "error_code": code}))
	return true
}

// signupRefusal returns the typed refusal behind a RegisterResponse message,
// or nil when the message is not one.
func signupRefusal(message string) error {
	switch message {
	case grpcutil.SignupRefusedMessage:
		return grpcutil.SignupRefusedError()
	case grpcutil.NetworkRefusedMessage:
		return grpcutil.NetworkRefusedError()
	case grpcutil.SignupsPausedMessage:
		return grpcutil.SignupsPausedError()
	}
	return nil
}

// behaviorJSON represents client-side behavioral signals sent as JSON
type behaviorJSON struct {
	FormShownAt int64 `json:"formShownAt"`
	SubmittedAt int64 `json:"submittedAt"`
	Mouse       bool  `json:"mouse"`
	Typed       bool  `json:"typed"`
}

// handleBotCheckError writes a distinct HTTP 403 + BOT_CHECK_FAILED response
// when Commodore signalled a bot-verification failure, and returns true to
// short-circuit the caller. Returns false for any other error so the caller
// can continue with its normal error handling.
func handleBotCheckError(c *gin.Context, err error) bool {
	if !grpcutil.IsBotCheckFailed(err) {
		return false
	}
	middleware.MarkAuthFailure(c, middleware.AuthFailureBotCheck)
	c.JSON(http.StatusForbidden, gin.H{
		"error":      "browser verification required",
		"error_code": "BOT_CHECK_FAILED",
	})
	return true
}

func handleEmailNotVerifiedLoginStatusError(c *gin.Context, err error) bool {
	if !grpcutil.IsEmailNotVerified(err) {
		return false
	}
	c.JSON(http.StatusForbidden, gin.H{
		"error":      "email not verified",
		"error_code": emailNotVerifiedErrorCode,
	})
	return true
}

// parseBehavior converts JSON behavior string to proto BehaviorData
func parseBehavior(behaviorStr string) *commodorepb.BehaviorData {
	if behaviorStr == "" {
		return nil
	}
	var b behaviorJSON
	if err := json.Unmarshal([]byte(behaviorStr), &b); err != nil {
		return nil
	}
	return &commodorepb.BehaviorData{
		FormShownAt: b.FormShownAt,
		SubmittedAt: b.SubmittedAt,
		Mouse:       b.Mouse,
		Typed:       b.Typed,
	}
}

// LoginThrottle bounds failed password sign-ins per account.
type LoginThrottle interface {
	Blocked(email string) (blocked bool, retryAfterSeconds int)
	Failed(email string)
}

var sessionCookies = []string{accessTokenCookie, refreshTokenCookie, tenantIDCookie}

// AuthHandlers handles authentication requests using gRPC client
type AuthHandlers struct {
	commodore     commodore.Interface
	logger        logging.Logger
	cookieDomain  string
	sessionGeoIP  *geoip.Reader
	runtime       func() AuthRuntime
	loginThrottle LoginThrottle
}

// AuthConfig configures AuthHandlers.
type AuthConfig struct {
	SessionGeoIP *geoip.Reader
	// CookieDomain is the parent domain on which session cookies are expired.
	// Session cookies themselves are only set for the request host. A leading
	// dot is ignored.
	CookieDomain string
	// Runtime is read on each request, so an env-file reload takes effect.
	Runtime func() AuthRuntime
	// LoginThrottle refuses password sign-in for an account that failed too
	// often. Nil applies no per-account limit.
	LoginThrottle LoginThrottle
}

// AuthRuntime holds the auth settings read on each request.
type AuthRuntime struct {
	JWTSecret []byte
	// SecureCookies sets the Secure attribute on auth cookies. It is false in
	// development, where the web app is served over plain HTTP.
	SecureCookies bool
	// WebappPublicURL is the public web application URL returned to native
	// clients for browser handoff.
	WebappPublicURL string
}

// NewAuthHandlers creates a new auth handlers instance.
func NewAuthHandlers(commodoreClient commodore.Interface, logger logging.Logger, cfg AuthConfig) *AuthHandlers {
	return &AuthHandlers{
		commodore:     commodoreClient,
		logger:        logger,
		sessionGeoIP:  cfg.SessionGeoIP,
		cookieDomain:  strings.TrimPrefix(strings.TrimSpace(cfg.CookieDomain), "."),
		runtime:       cfg.Runtime,
		loginThrottle: cfg.LoginThrottle,
	}
}

// runtimeSettings returns the current per-request settings. Handlers built
// without a Runtime getter use the zero value: non-secure cookies and no
// webapp URL.
func (h *AuthHandlers) runtimeSettings() AuthRuntime {
	if h.runtime == nil {
		return AuthRuntime{}
	}
	return h.runtime()
}

// setSessionCookies stores a sign-in or refresh in HttpOnly cookies that a
// browser sends to the Bridge host only. Customers run edges on names below the
// platform domain, so a cookie with a Domain attribute would reach their machines.
//
// The tokens are stored under the __Host- names, which no other host can plant,
// and under the plain names, the only ones v0.3.23 reads. Browsers refuse a
// __Host- cookie without Secure, so plain-HTTP development gets the plain names.
func (h *AuthHandlers) setSessionCookies(c *gin.Context, resp *commodorepb.AuthResponse) {
	// A browser keeps a wider cookie of the same name next to this one and may
	// send it first.
	h.expireWideSessionCookies(c)
	secure := h.runtimeSettings().SecureCookies
	c.SetSameSite(http.SameSiteLaxMode)
	if resp.GetToken() != "" {
		c.SetCookie(accessTokenCookie, resp.GetToken(), accessTokenMaxAge, "/", "", secure, true)
		if secure {
			c.SetCookie(auth.HostAccessTokenCookie, resp.GetToken(), accessTokenMaxAge, "/", "", true, true)
		}
	}
	if resp.GetRefreshToken() != "" {
		c.SetCookie(refreshTokenCookie, resp.GetRefreshToken(), refreshTokenMaxAge, "/", "", secure, true)
		if secure {
			c.SetCookie(auth.HostRefreshTokenCookie, resp.GetRefreshToken(), refreshTokenMaxAge, "/", "", true, true)
		}
	}
	if tenantID := resp.GetUser().GetTenantId(); tenantID != "" {
		c.SetCookie(tenantIDCookie, tenantID, accessTokenMaxAge, "/", "", secure, true)
	}
}

// clearSessionCookies removes the session from the browser. The attributes must
// match those the cookies were set with.
func (h *AuthHandlers) clearSessionCookies(c *gin.Context) {
	h.expireWideSessionCookies(c)
	secure := h.runtimeSettings().SecureCookies
	for _, name := range sessionCookies {
		c.SetCookie(name, "", -1, "/", "", secure, true)
	}
	if secure {
		c.SetCookie(auth.HostAccessTokenCookie, "", -1, "/", "", true, true)
		c.SetCookie(auth.HostRefreshTokenCookie, "", -1, "/", "", true, true)
	}
}

// expireConflictingRefreshCookies removes parent-domain refresh cookies from a
// browser that sends several different ones. A request does not show which
// domain or path a cookie has, so every path that covers this request is
// expired. The site-wide path goes last, on a second request: it may hold the
// genuine session of a release before v0.3.23. Partitioned cookies are stored
// apart and only a Partitioned Set-Cookie removes them.
func (h *AuthHandlers) expireConflictingRefreshCookies(c *gin.Context) {
	path := strings.TrimRight(c.Request.URL.Path, "/")
	paths := []string{path + "/"}
	for path != "" {
		paths = append(paths, path)
		path = path[:strings.LastIndex(path, "/")]
		if path != "" {
			paths = append(paths, path+"/")
		}
	}
	if _, err := c.Cookie(sessionConflictCookie); err == nil {
		paths = append(paths, "/")
	}
	secure := h.runtimeSettings().SecureCookies
	for _, path := range paths {
		for _, partitioned := range []bool{false, true} {
			http.SetCookie(c.Writer, &http.Cookie{
				Name: refreshTokenCookie, MaxAge: -1, Path: path, Domain: h.cookieDomain,
				Secure: secure || partitioned, HttpOnly: true, SameSite: http.SameSiteLaxMode, Partitioned: partitioned,
			})
		}
	}
	c.SetCookie(sessionConflictCookie, "1", 600, "/", "", true, true)
}

// expireWideSessionCookies removes session cookies that cover the whole parent
// domain.
func (h *AuthHandlers) expireWideSessionCookies(c *gin.Context) {
	if h.cookieDomain == "" {
		return
	}
	secure := h.runtimeSettings().SecureCookies
	for _, name := range sessionCookies {
		c.SetCookie(name, "", -1, "/", h.cookieDomain, secure, true)
	}
}

// Login handles user login
func (h *AuthHandlers) Login() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Email          string `json:"email" binding:"required,email"`
			Password       string `json:"password" binding:"required"`
			TurnstileToken string `json:"turnstile_token"`
			PhoneNumber    string `json:"phone_number"`
			HumanCheck     string `json:"human_check"`
			Behavior       string `json:"behavior"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		if h.loginThrottle != nil {
			if blocked, retryAfter := h.loginThrottle.Blocked(req.Email); blocked {
				middleware.MarkAuthFailure(c, middleware.AuthFailureAccountThrottled)
				c.Header("Retry-After", strconv.Itoa(retryAfter))
				c.JSON(http.StatusTooManyRequests, gin.H{
					"error":       "too many failed sign-in attempts for this account; try again later or reset the password",
					"error_code":  "ACCOUNT_THROTTLED",
					"retry_after": retryAfter,
				})
				return
			}
		}

		resp, err := h.commodore.Login(c.Request.Context(), &commodorepb.LoginRequest{
			Email:          req.Email,
			Password:       req.Password,
			TurnstileToken: req.TurnstileToken,
			PhoneNumber:    req.PhoneNumber,
			HumanCheck:     req.HumanCheck,
			Behavior:       parseBehavior(req.Behavior),
		})
		if err != nil {
			h.logger.WithError(err).Debug("Login failed")
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			if handleBotCheckError(c, err) {
				return
			}
			if handleEmailNotVerifiedLoginStatusError(c, err) {
				return
			}
			// A deactivated account answers only after the password matched.
			if handleRefusal(c, err, http.StatusUnauthorized) {
				return
			}
			if h.loginThrottle != nil && status.Code(err) == codes.Unauthenticated {
				h.loginThrottle.Failed(req.Email)
			}
			errMsg := gatewayerrors.SanitizeGRPCError(err, "invalid credentials", nil)
			c.JSON(http.StatusUnauthorized, gin.H{"error": errMsg})
			return
		}

		h.setSessionCookies(c, resp)

		// Return user data (no tokens in body for security)
		c.JSON(http.StatusOK, gin.H{
			"user":       userToJSON(resp.User),
			"expires_at": resp.ExpiresAt.AsTime(),
		})
	}
}

// WalletChallenge issues the single-use message that must be signed for wallet
// login or linking. Authentication never requires or settles a payment.
func (h *AuthHandlers) WalletChallenge() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Address string `json:"address" binding:"required"`
			ChainID uint64 `json:"chain_id" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}
		resp, err := h.commodore.IssueWalletChallenge(c.Request.Context(), req.Address, req.ChainID)
		if err != nil {
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			errMsg := gatewayerrors.SanitizeGRPCError(err, "failed to issue wallet challenge", walletLoginAllowedErrors)
			c.JSON(http.StatusBadRequest, gin.H{"error": errMsg})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"message":    resp.GetMessage(),
			"expires_at": resp.GetExpiresAt().AsTime(),
		})
	}
}

// WalletLogin handles wallet-based authentication
func (h *AuthHandlers) WalletLogin() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Address      string `json:"address" binding:"required"`
			Message      string `json:"message" binding:"required"`
			Signature    string `json:"signature" binding:"required"`
			UTMSource    string `json:"utm_source"`
			UTMMedium    string `json:"utm_medium"`
			UTMCampaign  string `json:"utm_campaign"`
			UTMContent   string `json:"utm_content"`
			UTMTerm      string `json:"utm_term"`
			ReferralCode string `json:"referral_code"`
			LandingPage  string `json:"landing_page"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		utmSource := req.UTMSource
		if utmSource == "" {
			utmSource = c.Query("utm_source")
		}
		utmMedium := req.UTMMedium
		if utmMedium == "" {
			utmMedium = c.Query("utm_medium")
		}
		utmCampaign := req.UTMCampaign
		if utmCampaign == "" {
			utmCampaign = c.Query("utm_campaign")
		}
		utmContent := req.UTMContent
		if utmContent == "" {
			utmContent = c.Query("utm_content")
		}
		utmTerm := req.UTMTerm
		if utmTerm == "" {
			utmTerm = c.Query("utm_term")
		}
		referralCode := req.ReferralCode
		if referralCode == "" {
			referralCode = c.Query("referral_code")
		}
		if referralCode == "" {
			referralCode = c.Query("ref")
		}

		resp, err := h.commodore.WalletLogin(c.Request.Context(), req.Address, req.Message, req.Signature, attribution.Enrich(c.Request, &commonpb.SignupAttribution{
			SignupChannel: "wallet",
			SignupMethod:  "wallet_ethereum",
			UtmSource:     utmSource,
			UtmMedium:     utmMedium,
			UtmCampaign:   utmCampaign,
			UtmContent:    utmContent,
			UtmTerm:       utmTerm,
			ReferralCode:  referralCode,
			LandingPage:   req.LandingPage,
		}))
		if err != nil {
			h.logger.WithError(err).Debug("Wallet login failed")
			if middleware.WriteSignupRateLimited(c.Writer, err) {
				return
			}
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			if handleRefusal(c, err, http.StatusUnauthorized) {
				return
			}
			errMsg := gatewayerrors.SanitizeGRPCError(err, "wallet authentication failed", walletLoginAllowedErrors)
			c.JSON(http.StatusUnauthorized, gin.H{"error": errMsg})
			return
		}

		h.setSessionCookies(c, resp)

		// Return user data (no tokens in body for security)
		c.JSON(http.StatusOK, gin.H{
			"user":       userToJSON(resp.User),
			"expires_at": resp.ExpiresAt.AsTime(),
		})
	}
}

// Register handles user registration
func (h *AuthHandlers) Register() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Email          string `json:"email" binding:"required,email"`
			Password       string `json:"password" binding:"required,min=8"`
			FirstName      string `json:"first_name"` // Optional - can be added later in settings
			LastName       string `json:"last_name"`  // Optional - can be added later in settings
			PhoneNumber    string `json:"phone_number"`
			TurnstileToken string `json:"turnstile_token"`
			HumanCheck     string `json:"human_check"`
			Behavior       string `json:"behavior"`
			UTMSource      string `json:"utm_source"`
			UTMMedium      string `json:"utm_medium"`
			UTMCampaign    string `json:"utm_campaign"`
			UTMContent     string `json:"utm_content"`
			UTMTerm        string `json:"utm_term"`
			ReferralCode   string `json:"referral_code"`
			LandingPage    string `json:"landing_page"`
			TermsVersion   string `json:"terms_version"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		utmSource := req.UTMSource
		if utmSource == "" {
			utmSource = c.Query("utm_source")
		}
		utmMedium := req.UTMMedium
		if utmMedium == "" {
			utmMedium = c.Query("utm_medium")
		}
		utmCampaign := req.UTMCampaign
		if utmCampaign == "" {
			utmCampaign = c.Query("utm_campaign")
		}
		utmContent := req.UTMContent
		if utmContent == "" {
			utmContent = c.Query("utm_content")
		}
		utmTerm := req.UTMTerm
		if utmTerm == "" {
			utmTerm = c.Query("utm_term")
		}
		referralCode := req.ReferralCode
		if referralCode == "" {
			referralCode = c.Query("referral_code")
		}
		if referralCode == "" {
			referralCode = c.Query("ref")
		}
		resp, err := h.commodore.Register(c.Request.Context(), &commodorepb.RegisterRequest{
			Email:          req.Email,
			Password:       req.Password,
			FirstName:      req.FirstName,
			LastName:       req.LastName,
			PhoneNumber:    req.PhoneNumber,
			TurnstileToken: req.TurnstileToken,
			HumanCheck:     req.HumanCheck,
			Behavior:       parseBehavior(req.Behavior),
			TermsVersion:   req.TermsVersion,
			Attribution: attribution.Enrich(c.Request, &commonpb.SignupAttribution{
				SignupChannel: "web",
				SignupMethod:  "email_password",
				UtmSource:     utmSource,
				UtmMedium:     utmMedium,
				UtmCampaign:   utmCampaign,
				UtmContent:    utmContent,
				UtmTerm:       utmTerm,
				ReferralCode:  referralCode,
				LandingPage:   req.LandingPage,
			}),
		})
		if err != nil {
			if handleBotCheckError(c, err) {
				return
			}
			h.logger.WithError(err).Error("Registration failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "registration failed"})
			return
		}

		if !resp.Success {
			if handleRefusal(c, signupRefusal(resp.Message), http.StatusBadRequest) {
				return
			}
			message := gatewayerrors.SanitizeMessage(resp.Message, "registration failed", registerAllowedErrors)
			c.JSON(http.StatusBadRequest, gin.H{"error": message})
			return
		}

		c.JSON(http.StatusCreated, gin.H{
			"success": resp.Success,
			"message": resp.Message,
		})
	}
}

// Logout handles user logout
func (h *AuthHandlers) Logout() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Extract token from Authorization header
		authHeader := c.GetHeader("Authorization")
		token := strings.TrimPrefix(authHeader, "Bearer ")

		resp, err := h.commodore.Logout(c.Request.Context(), token)
		if err != nil {
			if status.Code(err) == codes.FailedPrecondition {
				c.JSON(http.StatusConflict, gin.H{"error": "renew this session before signing out", "error_code": "SESSION_REFRESH_REQUIRED"})
				return
			}
			h.logger.WithError(err).Error("Logout failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "logout failed"})
			return
		}

		h.clearSessionCookies(c)

		c.JSON(http.StatusOK, gin.H{
			"success": resp.Success,
			"message": resp.Message,
		})
	}
}

// statusClientClosedRequest is the status recorded for a request whose client
// disconnected before the response, following nginx's 499. The client never
// reads it; it keeps such requests out of the 5xx counts.
const statusClientClosedRequest = 499

// clientCancelled reports whether the request's client went away, which
// cancels the request context. Whatever the downstream call then returned,
// no response can reach that client.
func clientCancelled(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}

// RefreshToken handles token refresh
func (h *AuthHandlers) RefreshToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		session := auth.ReadSessionCookies(c.Request)
		if session.Conflict {
			h.logger.WithField("path", c.Request.URL.Path).Warn("Browser sent several different refresh cookies; expiring the parent-domain ones")
			h.expireConflictingRefreshCookies(c)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session cookies conflict; try again", "error_code": "SESSION_COOKIE_CONFLICT"})
			return
		}
		refreshToken := session.Refresh
		if refreshToken == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "refresh token not found"})
			return
		}

		resp, err := h.commodore.RefreshToken(c.Request.Context(), refreshToken)
		if err != nil {
			// A client that went away cancelled the refresh; that is not an
			// outage, so it is logged as a client fault and answered with
			// 499 instead of counting as a 503.
			if clientCancelled(c.Request.Context()) {
				h.logger.WithError(err).Info("Token refresh abandoned by the client")
				c.AbortWithStatus(statusClientClosedRequest)
				return
			}
			// Only a definitive rejection may destroy the session. Clearing
			// cookies on transient errors (or on the losing side of a
			// concurrent refresh) would wipe the valid cookies a winning
			// refresh just set.
			if st, ok := status.FromError(err); ok && st.Code() == codes.Unauthenticated {
				h.logger.WithError(err).Info("Token refresh rejected")
				h.clearSessionCookies(c)
				if handleRefusal(c, err, http.StatusUnauthorized) {
					return
				}
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired refresh token"})
				return
			}
			h.logger.WithError(err).Error("Token refresh failed")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
			return
		}

		h.setSessionCookies(c, resp)

		// Return user data (no tokens in body for security)
		c.JSON(http.StatusOK, gin.H{
			"user":       userToJSON(resp.User),
			"expires_at": resp.ExpiresAt.AsTime(),
		})
	}
}

// VerifyEmail handles email verification
func (h *AuthHandlers) VerifyEmail() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Token string `json:"token" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.VerifyEmail(c.Request.Context(), req.Token)
		if err != nil {
			h.logger.WithError(err).Error("Email verification failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "verification failed"})
			return
		}

		if !resp.Success {
			middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
			message := gatewayerrors.SanitizeMessage(resp.Message, "verification failed", verifyEmailAllowedErrors)
			c.JSON(http.StatusBadRequest, gin.H{"error": message})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success":          resp.Success,
			"already_verified": resp.GetAlreadyVerified(),
			"message":          resp.Message,
		})
	}
}

// ResendVerification handles resending verification email
func (h *AuthHandlers) ResendVerification() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Email          string `json:"email" binding:"required,email"`
			TurnstileToken string `json:"turnstile_token"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.ResendVerification(c.Request.Context(), req.Email, req.TurnstileToken)
		if err != nil {
			h.logger.WithError(err).Error("Resend verification failed")
			if handleBotCheckError(c, err) {
				return
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "verification email is temporarily unavailable"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success": resp.Success,
			"message": resp.Message,
		})
	}
}

// ForgotPassword handles forgot password request
func (h *AuthHandlers) ForgotPassword() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Email          string `json:"email" binding:"required,email"`
			TurnstileToken string `json:"turnstile_token"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.ForgotPassword(c.Request.Context(), req.Email, req.TurnstileToken)
		if err != nil {
			h.logger.WithError(err).Error("Forgot password failed")
			if handleBotCheckError(c, err) {
				return
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "password reset is temporarily unavailable"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success": resp.Success,
			"message": resp.Message,
		})
	}
}

// WebappURL exposes the configured webapp origin/base path to native clients
// so browser handoff uses the same public URL as hosted login.
func (h *AuthHandlers) WebappURL() gin.HandlerFunc {
	return func(c *gin.Context) {
		webappURL := strings.TrimRight(strings.TrimSpace(h.runtimeSettings().WebappPublicURL), "/")
		if webappURL == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "webapp public URL is not configured"})
			return
		}
		parsed, err := url.Parse(webappURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "webapp public URL is invalid"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"webapp_url": webappURL})
	}
}

// AuthorizeComplete handles POST /auth/authorize/complete — the webapp
// /authorize page calls this after the signed-in user clicks "Approve". The
// user_id/tenant_id forwarded to Commodore come from the verified JWT
// session (gateway's authInterceptor propagates them via gRPC metadata);
// the client cannot supply them.
func (h *AuthHandlers) AuthorizeComplete() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req authorizationInput
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		ctx, valid := h.authorizationContext(c, req)
		if !valid {
			return
		}
		resp, err := h.commodore.CompleteAuthorization(ctx, &commodorepb.CompleteAuthorizationRequest{
			ClientId:            req.ClientID,
			RedirectUri:         req.RedirectURI,
			CodeChallenge:       req.CodeChallenge,
			CodeChallengeMethod: req.CodeChallengeMethod,
			Scope:               req.Scope,
			State:               req.State,
		})
		if err != nil {
			h.logger.WithError(err).Debug("CompleteAuthorization failed")
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			st, ok := status.FromError(err)
			if ok && st.Code() == codes.InvalidArgument {
				c.JSON(http.StatusBadRequest, gin.H{"error": st.Message()})
				return
			}
			if ok && st.Code() == codes.PermissionDenied {
				c.JSON(http.StatusForbidden, gin.H{"error": st.Message()})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "authorization failed"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"code":       resp.Code,
			"expires_at": resp.ExpiresAt.AsTime(),
		})
	}
}

// OAuthToken exchanges PKCE codes or refresh tokens for native clients.
// Tokens are returned in JSON; browser cookies are never read or modified.
func (h *AuthHandlers) OAuthToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		var req struct {
			GrantType    string `json:"grant_type"`
			RefreshToken string `json:"refresh_token"`
			Code         string `json:"code"`
			CodeVerifier string `json:"code_verifier"`
			ClientID     string `json:"client_id"`
			RedirectURI  string `json:"redirect_uri"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
			return
		}

		var resp *commodorepb.AuthResponse
		var err error
		switch req.GrantType {
		case "refresh_token":
			if strings.TrimSpace(req.RefreshToken) == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
				return
			}
			resp, err = h.commodore.RefreshToken(c.Request.Context(), req.RefreshToken)
			if err != nil {
				if status.Code(err) == codes.Unauthenticated {
					h.logRefusal(c, "OAuth token refused", "invalid or expired refresh token")
					middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_grant"})
				} else {
					h.logger.WithError(err).WithField("client_ip", sharedmw.AttributedClientIP(c)).Warn("OAuth token refresh failed")
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": "temporarily_unavailable"})
				}
				return
			}
		case "", "authorization_code":
			// The tray's code exchange may omit grant_type.
			if req.Code == "" || req.CodeVerifier == "" || req.ClientID == "" || req.RedirectURI == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
				return
			}
			resp, err = h.commodore.ExchangeAuthorizationCode(c.Request.Context(), &commodorepb.ExchangeAuthorizationCodeRequest{
				Code: req.Code, CodeVerifier: req.CodeVerifier,
				ClientId: req.ClientID, RedirectUri: req.RedirectURI,
			})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported_grant_type"})
			return
		}
		if err != nil {
			if isAuthServiceUnavailable(err) {
				h.logger.WithError(err).WithField("client_ip", sharedmw.AttributedClientIP(c)).Warn("OAuth code exchange failed")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			st, _ := status.FromError(err)
			switch st.Code() {
			case codes.Unauthenticated, codes.PermissionDenied:
				h.logRefusal(c, "OAuth token refused", "invalid authorization code")
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_grant"})
			case codes.AlreadyExists:
				h.logRefusal(c, "OAuth token refused", "authorization code already used")
				middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_grant", "error_description": "authorization code already used"})
			default:
				h.logger.WithError(err).WithField("client_ip", sharedmw.AttributedClientIP(c)).Warn("OAuth code exchange failed")
				c.JSON(http.StatusInternalServerError, gin.H{"error": "token exchange failed"})
			}
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"access_token":  resp.Token,
			"refresh_token": resp.RefreshToken,
			"token_type":    "Bearer",
			"expires_at":    resp.ExpiresAt.AsTime(),
			"user":          userToJSON(resp.User),
		})
	}
}

// logRefusal records a refused sign-in with the caller's address and a reason
// that contains nothing the caller presented.
func (h *AuthHandlers) logRefusal(c *gin.Context, message, reason string) {
	h.logger.WithFields(logging.Fields{
		"client_ip": sharedmw.AttributedClientIP(c),
		"reason":    reason,
	}).Info(message)
}

// DeviceStart handles POST /auth/device/start — CLI begins a device-code
// grant. No authentication required.
func (h *AuthHandlers) DeviceStart() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			ClientID string `json:"client_id" binding:"required"`
			Scope    string `json:"scope"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.StartDeviceAuthorization(c.Request.Context(), &commodorepb.StartDeviceAuthorizationRequest{
			ClientId: req.ClientID,
			Scope:    req.Scope,
		})
		if err != nil {
			h.logger.WithError(err).Debug("StartDeviceAuthorization failed")
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			st, _ := status.FromError(err)
			if st.Code() == codes.PermissionDenied || st.Code() == codes.InvalidArgument {
				c.JSON(http.StatusBadRequest, gin.H{"error": st.Message()})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "device authorization failed"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"device_code":               resp.DeviceCode,
			"user_code":                 resp.UserCode,
			"verification_uri":          resp.VerificationUri,
			"verification_uri_complete": resp.VerificationUriComplete,
			"expires_in":                resp.ExpiresInSeconds,
			"interval":                  resp.IntervalSeconds,
		})
	}
}

// DevicePoll handles POST /auth/device/poll — CLI polls for completion. On
// approval, returns access + refresh tokens in body. On pending markers,
// returns HTTP 400/429 with the RFC 8628 §3.5 error code. A code that was
// never issued to this client is RFC 6749 §5.2 invalid_grant and counts as a
// failed sign-in; the pending markers do not.
func (h *AuthHandlers) DevicePoll() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			DeviceCode string `json:"device_code" binding:"required"`
			ClientID   string `json:"client_id" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.PollDeviceAuthorization(c.Request.Context(), &commodorepb.PollDeviceAuthorizationRequest{
			DeviceCode: req.DeviceCode,
			ClientId:   req.ClientID,
		})
		if err != nil {
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			st, _ := status.FromError(err)
			marker := st.Message()
			if st.Code() == codes.PermissionDenied {
				// A Commodore of an earlier release refuses an unknown code
				// with this code, whose message its sanitizer replaces.
				marker = "INVALID_GRANT"
			}
			switch marker {
			case "INVALID_GRANT":
				middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
				h.logRefusal(c, "Device code refused", "unknown device code or client")
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_grant", "error_code": marker})
			case "AUTHORIZATION_PENDING":
				c.JSON(http.StatusBadRequest, gin.H{"error": "authorization_pending", "error_code": marker})
			case "SLOW_DOWN":
				c.JSON(http.StatusTooManyRequests, gin.H{"error": "slow_down", "error_code": marker})
			case "ACCESS_DENIED":
				c.JSON(http.StatusForbidden, gin.H{"error": "access_denied", "error_code": marker})
			case "EXPIRED_TOKEN":
				c.JSON(http.StatusGone, gin.H{"error": "expired_token", "error_code": marker})
			default:
				h.logger.WithError(err).Debug("PollDeviceAuthorization failed")
				c.JSON(http.StatusInternalServerError, gin.H{"error": "device poll failed"})
			}
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"access_token":  resp.Token,
			"refresh_token": resp.RefreshToken,
			"token_type":    "Bearer",
			"expires_at":    resp.ExpiresAt.AsTime(),
			"user":          userToJSON(resp.User),
		})
	}
}

// DeviceLookup handles POST /auth/device/lookup — the webapp /device page
// calls this before approval so the user can see which client requested the
// session.
func (h *AuthHandlers) DeviceLookup() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			UserCode string `json:"user_code" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.LookupDeviceAuthorization(c.Request.Context(), &commodorepb.LookupDeviceAuthorizationRequest{
			UserCode: req.UserCode,
		})
		if err != nil {
			h.logger.WithError(err).Debug("LookupDeviceAuthorization failed")
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			st, _ := status.FromError(err)
			switch st.Code() {
			case codes.NotFound:
				middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
				c.JSON(http.StatusNotFound, gin.H{"error": st.Message()})
			case codes.InvalidArgument:
				c.JSON(http.StatusBadRequest, gin.H{"error": st.Message()})
			case codes.FailedPrecondition:
				c.JSON(http.StatusConflict, gin.H{"error": st.Message()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": "device lookup failed"})
			}
			return
		}

		var expiresAt, requestedAt any
		if resp.ExpiresAt != nil {
			expiresAt = resp.ExpiresAt.AsTime()
		}
		if resp.GetRequestedAt() != nil {
			requestedAt = resp.GetRequestedAt().AsTime()
		}
		c.JSON(http.StatusOK, gin.H{
			"client_id":    resp.ClientId,
			"scope":        resp.Scope,
			"expires_at":   expiresAt,
			"device_label": resp.GetDeviceLabel(), "client_version": resp.GetClientVersion(),
			"request_ip": resp.GetRequestIp(), "user_agent": resp.GetUserAgent(), "location": resp.GetLocation(),
			"requested_at": requestedAt,
		})
	}
}

// DeviceApprove handles POST /auth/device/approve — the webapp /device page
// calls this after the signed-in user confirms the displayed user_code.
// user_id/tenant_id come from the verified JWT session.
func (h *AuthHandlers) DeviceApprove() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			UserCode string `json:"user_code" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.ApproveDeviceAuthorization(c.Request.Context(), &commodorepb.ApproveDeviceAuthorizationRequest{
			UserCode: req.UserCode,
		})
		if err != nil {
			h.logger.WithError(err).Debug("ApproveDeviceAuthorization failed")
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			st, _ := status.FromError(err)
			switch st.Code() {
			case codes.NotFound:
				middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
				c.JSON(http.StatusNotFound, gin.H{"error": st.Message()})
			case codes.InvalidArgument:
				c.JSON(http.StatusBadRequest, gin.H{"error": st.Message()})
			case codes.FailedPrecondition:
				c.JSON(http.StatusConflict, gin.H{"error": st.Message()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": "device approval failed"})
			}
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success":   resp.Success,
			"client_id": resp.ClientId,
		})
	}
}

func (h *AuthHandlers) ResetPassword() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Token    string `json:"token" binding:"required"`
			Password string `json:"password" binding:"required,min=8"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.ResetPassword(c.Request.Context(), req.Token, req.Password)
		if err != nil {
			h.logger.WithError(err).Error("Password reset failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "password reset failed"})
			return
		}

		if !resp.Success {
			if strings.Contains(resp.Message, "invalid or expired") {
				middleware.MarkAuthFailure(c, middleware.AuthFailureInvalidToken)
			}
			message := gatewayerrors.SanitizeMessage(resp.Message, "password reset failed", resetPasswordAllowedErrors)
			c.JSON(http.StatusBadRequest, gin.H{"error": message})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success": resp.Success,
			"message": resp.Message,
		})
	}
}

// GetMe handles get current user profile
func (h *AuthHandlers) GetMe() gin.HandlerFunc {
	return func(c *gin.Context) {
		user, err := h.commodore.GetMe(c.Request.Context())
		if err != nil {
			h.logger.WithError(err).Error("Get profile failed")
			if isAuthServiceUnavailable(err) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service temporarily unavailable"})
				return
			}
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		c.JSON(http.StatusOK, userToJSON(user))
	}
}

func isAuthServiceUnavailable(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	default:
		return false
	}
}

// UpdateMe handles update current user profile
func (h *AuthHandlers) UpdateMe() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			FirstName   *string `json:"first_name"`
			LastName    *string `json:"last_name"`
			PhoneNumber *string `json:"phone_number"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		pbReq := &commodorepb.UpdateMeRequest{}
		if req.FirstName != nil {
			pbReq.FirstName = req.FirstName
		}
		if req.LastName != nil {
			pbReq.LastName = req.LastName
		}
		if req.PhoneNumber != nil {
			pbReq.PhoneNumber = req.PhoneNumber
		}

		user, err := h.commodore.UpdateMe(c.Request.Context(), pbReq)
		if err != nil {
			h.logger.WithError(err).Error("Update profile failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "update failed"})
			return
		}

		c.JSON(http.StatusOK, userToJSON(user))
	}
}

// UpdateNewsletter handles newsletter subscription update
func (h *AuthHandlers) UpdateNewsletter() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Subscribed bool `json:"subscribed"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
			return
		}

		resp, err := h.commodore.UpdateNewsletter(c.Request.Context(), req.Subscribed)
		if err != nil {
			h.logger.WithError(err).Error("Update newsletter failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "update failed"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success": resp.Success,
			"message": resp.Message,
		})
	}
}

// GetNewsletterStatus returns the user's current newsletter subscription status
func (h *AuthHandlers) GetNewsletterStatus() gin.HandlerFunc {
	return func(c *gin.Context) {
		subscribed, err := h.commodore.GetNewsletterStatus(c.Request.Context())
		if err != nil {
			h.logger.WithError(err).Error("Get newsletter status failed")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get status"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"subscribed": subscribed,
		})
	}
}

// userToJSON converts a proto User to a JSON-friendly map
func userToJSON(u *commodorepb.User) map[string]any {
	if u == nil {
		return nil
	}
	result := map[string]any{
		"id":                u.Id,
		"tenant_id":         u.TenantId,
		"email":             u.Email,
		"first_name":        u.FirstName,
		"last_name":         u.LastName,
		"role":              u.Role,
		"permissions":       u.Permissions,
		"is_active":         u.IsActive,
		"is_verified":       u.IsVerified,
		"platform_operator": u.PlatformOperator,
		"created_at":        u.CreatedAt.AsTime(),
		"updated_at":        u.UpdatedAt.AsTime(),
	}
	if u.LastLoginAt != nil {
		result["last_login_at"] = u.LastLoginAt.AsTime()
	}
	return result
}
