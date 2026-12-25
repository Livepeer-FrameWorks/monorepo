package resolvers

import (
	"context"
	"fmt"
	"math"
	"time"

	"frameworks/api_gateway/graph/model"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

// DoLogin handles user authentication business logic
// Note: Auth is typically handled via REST (/auth/login), not GraphQL
func (r *Resolver) DoLogin(ctx context.Context, req *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("login").Observe(time.Since(start).Seconds())
		}
	}()

	// Call Commodore login endpoint
	authResp, err := r.Clients.Commodore.Login(ctx, req)
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Failed to authenticate user")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("login", "error").Inc()
		}
		return nil, fmt.Errorf("authentication failed")
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("login", "success").Inc()
	}
	return authResp, nil
}

// DoRegister handles user registration business logic
func (r *Resolver) DoRegister(ctx context.Context, email, password, firstName, lastName string) (*commodorepb.RegisterResponse, error) {
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("register").Observe(time.Since(start).Seconds())
		}
	}()

	// Call Commodore register endpoint
	authResp, err := r.Clients.Commodore.Register(ctx, &commodorepb.RegisterRequest{
		Email:     email,
		Password:  password,
		FirstName: firstName,
		LastName:  lastName,
	})
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Failed to register user")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("register", "error").Inc()
		}
		return nil, fmt.Errorf("registration failed")
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("register", "success").Inc()
	}
	return authResp, nil
}

// DoGetMe retrieves current user information
func (r *Resolver) DoGetMe(ctx context.Context) (*commodorepb.User, error) {
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("getMe").Observe(time.Since(start).Seconds())
		}
	}()

	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic user profile")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("getMe", "demo").Inc()
		}
		demoEmail := "developer@frameworks.demo"
		return &commodorepb.User{
			Id:        "5eedface-5e1f-da7a-face-5e1fda7a0001",
			Email:     &demoEmail,
			FirstName: "Demo",
			LastName:  "Developer",
		}, nil
	}

	// JWT token is in context, validated by middleware
	// gRPC uses metadata from context, not explicit token param
	if ctxkeys.GetJWTToken(ctx) == "" {
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("getMe", "auth_error").Inc()
		}
		return nil, fmt.Errorf("user not authenticated")
	}

	// Get user info from Commodore
	user, err := r.Clients.Commodore.GetMe(ctx)
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Failed to get user info")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("getMe", "error").Inc()
		}
		return nil, fmt.Errorf("failed to get user info")
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("getMe", "success").Inc()
	}
	return user, nil
}

// signInErrorMessage is the notice of a refused sign-in or link, else the
// upstream message when it contains one of the allowed texts, else fallback.
func signInErrorMessage(err error, fallback string, allowed ...string) string {
	if _, notice, refused := grpcutil.PublicRefusal(err); refused {
		return notice.Message
	}
	return gatewayerrors.SanitizeGRPCError(err, fallback, allowed)
}

// DoWalletLogin authenticates a user via wallet signature
func (r *Resolver) DoWalletLogin(ctx context.Context, input model.WalletLoginInput) (model.WalletLoginResult, error) {
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("walletLogin").Observe(time.Since(start).Seconds())
		}
	}()

	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Wallet login")
	}

	// Call Commodore wallet login
	authResp, err := r.Clients.Commodore.WalletLogin(ctx, input.Address, input.Message, input.Signature, nil)
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Wallet login failed")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("walletLogin", "error").Inc()
		}
		if retryAfter, limited := grpcutil.SignupRateLimited(err); limited {
			return &model.ValidationError{
				Message: fmt.Sprintf("%s (retry in %ds)", grpcutil.SignupRateLimitedMessage, int(math.Ceil(retryAfter.Seconds()))),
				Code:    ptrString(grpcutil.SignupRateLimitedReason),
			}, nil
		}
		message := signInErrorMessage(err, "wallet authentication failed", "signature", "expired")
		return &model.ValidationError{
			Message: message,
			Code:    ptrString("WALLET_AUTH_FAILED"),
		}, nil
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("walletLogin", "success").Inc()
	}

	expiresAt := time.Now().Add(15 * time.Minute)
	if authResp.ExpiresAt != nil {
		expiresAt = authResp.ExpiresAt.AsTime()
	}

	return &model.WalletLoginPayload{
		Token:        authResp.Token,
		User:         authResp.User,
		ExpiresAt:    expiresAt,
		IsNewAccount: authResp.IsNewUser,
	}, nil
}

// errAPITokenSignInMethods refuses an API token that would change how its user
// signs in: a linked wallet signs in with the user's full role, beyond any
// scope the token holds.
var errAPITokenSignInMethods = middleware.Forbidden("API tokens cannot change sign-in methods")

// DoLinkWallet links a wallet to the current user's account
func (r *Resolver) DoLinkWallet(ctx context.Context, input model.WalletLoginInput) (model.LinkWalletResult, error) {
	if ctxkeys.GetAuthType(ctx) == "api_token" {
		return nil, errAPITokenSignInMethods
	}
	if err := middleware.RequirePermission(ctx, "security:write"); err != nil {
		return nil, err
	}
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("linkWallet").Observe(time.Since(start).Seconds())
		}
	}()

	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Wallet linking")
	}

	// Requires authenticated user
	if ctxkeys.GetUserID(ctx) == "" {
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("linkWallet", "auth_error").Inc()
		}
		return &model.AuthError{
			Message: "Authentication required",
			Code:    ptrString("UNAUTHENTICATED"),
		}, nil
	}

	// Call Commodore link wallet
	walletPb, err := r.Clients.Commodore.LinkWallet(ctx, input.Address, input.Message, input.Signature)
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Link wallet failed")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("linkWallet", "error").Inc()
		}
		message := signInErrorMessage(err, "link wallet failed", "already linked", "signature")
		return &model.ValidationError{
			Message: message,
			Code:    ptrString("LINK_WALLET_FAILED"),
		}, nil
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("linkWallet", "success").Inc()
	}

	// Convert proto to model
	wallet := protoToWalletIdentity(walletPb)
	return &wallet, nil
}

// DoUnlinkWallet removes a wallet from the current user's account
func (r *Resolver) DoUnlinkWallet(ctx context.Context, walletID string) (model.UnlinkWalletResult, error) {
	if ctxkeys.GetAuthType(ctx) == "api_token" {
		return nil, errAPITokenSignInMethods
	}
	if err := middleware.RequirePermission(ctx, "security:write"); err != nil {
		return nil, err
	}
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("unlinkWallet").Observe(time.Since(start).Seconds())
		}
	}()

	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Wallet linking")
	}

	// Requires authenticated user
	if ctxkeys.GetUserID(ctx) == "" {
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("unlinkWallet", "auth_error").Inc()
		}
		return &model.AuthError{
			Message: "Authentication required",
			Code:    ptrString("UNAUTHENTICATED"),
		}, nil
	}

	// Call Commodore unlink wallet
	resp, err := r.Clients.Commodore.UnlinkWallet(ctx, walletID)
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Unlink wallet failed")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("unlinkWallet", "error").Inc()
		}
		message := gatewayerrors.SanitizeGRPCError(err, "wallet not found", []string{"not found"})
		return &model.NotFoundError{
			Message:      message,
			Code:         ptrString("WALLET_NOT_FOUND"),
			ResourceType: "WalletIdentity",
		}, nil
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("unlinkWallet", "success").Inc()
	}

	return &model.DeleteSuccess{
		DeletedID: walletID,
		Success:   resp.Success,
	}, nil
}

// DoLinkEmail adds an email to a wallet-only account (for postpaid upgrade path)
func (r *Resolver) DoLinkEmail(ctx context.Context, input model.LinkEmailInput) (model.LinkEmailResult, error) {
	start := time.Now()
	defer func() {
		if r.Metrics != nil {
			r.Metrics.Duration.WithLabelValues("linkEmail").Observe(time.Since(start).Seconds())
		}
	}()

	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Email linking")
	}

	if authErr := requireInteractiveSecurity(ctx); authErr != nil {
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("linkEmail", "auth_error").Inc()
		}
		return authSessionResultError[model.LinkEmailResult](authErr)
	}
	if ctxkeys.GetSessionID(ctx) == "" {
		return securitySessionRefreshRequired(), nil
	}

	// Call Commodore to link email
	resp, err := r.Clients.Commodore.LinkEmail(ctx, input.Email, input.Password)
	if err != nil {
		r.Logger.WithError(err).Log(gatewayerrors.LogLevel(err), "Link email failed")
		if r.Metrics != nil {
			r.Metrics.Operations.WithLabelValues("linkEmail", "error").Inc()
		}
		message := signInErrorMessage(err, "email link failed", "already linked", "invalid", "disposable email", "too many email link requests")
		return &model.ValidationError{
			Message: message,
			Code:    ptrString("EMAIL_LINK_FAILED"),
			Field:   ptrString("email"),
		}, nil
	}

	if r.Metrics != nil {
		r.Metrics.Operations.WithLabelValues("linkEmail", "success").Inc()
	}

	return &model.LinkEmailPayload{
		Success:          resp.Success,
		Message:          resp.Message,
		VerificationSent: resp.VerificationSent,
	}, nil
}

// protoToWalletIdentity converts proto WalletIdentity to model WalletIdentity
func protoToWalletIdentity(w *commodorepb.WalletIdentity) model.WalletIdentity {
	result := model.WalletIdentity{
		ID:        w.Id,
		Address:   w.WalletAddress,
		CreatedAt: w.CreatedAt.AsTime(),
	}
	if w.LastAuthAt != nil {
		t := w.LastAuthAt.AsTime()
		result.LastAuthAt = &t
	}
	return result
}

// ptrString returns a pointer to the given string
func ptrString(s string) *string {
	return &s
}
