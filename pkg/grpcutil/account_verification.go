package grpcutil

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// TrustErrorDomain scopes errors about a tenant's trust level.
	TrustErrorDomain = "trust.frameworks.network"
	// AccountVerificationRequiredReason refuses an action an unverified
	// account may not take: public playback, restreaming or pull sources.
	AccountVerificationRequiredReason = "ACCOUNT_VERIFICATION_REQUIRED"
	// AccountVerificationRequiredMessage is the public text of the refusal.
	AccountVerificationRequiredMessage = "Verify your account (add a card with no charge, or top up) to enable public playback."
	// TenantUnverifiedPlaybackReason is the machine-readable reason media
	// playback refusals carry for an unverified tenant's public viewers.
	TenantUnverifiedPlaybackReason = "tenant_unverified"
	// AccountVerificationPath is the web application's verification page.
	AccountVerificationPath = "/account/verify"
)

// AccountVerificationURL joins the web application's public URL and the
// verification page; it is empty when the web application URL is unknown.
func AccountVerificationURL(webappPublicURL string) string {
	base := strings.TrimRight(strings.TrimSpace(webappPublicURL), "/")
	if base == "" {
		return ""
	}
	return base + AccountVerificationPath
}

// AccountVerificationRequiredError refuses an action until the account is
// verified. verifyURL, when known, is where the owner verifies.
func AccountVerificationRequiredError(verifyURL string) error {
	st := status.New(codes.FailedPrecondition, AccountVerificationRequiredMessage)
	metadata := map[string]string{"public_message": AccountVerificationRequiredMessage}
	if verifyURL != "" {
		metadata["verify_url"] = verifyURL
	}
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{
		Domain: TrustErrorDomain, Reason: AccountVerificationRequiredReason, Metadata: metadata,
	})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// AccountVerificationRequired reports whether err refuses an action until the
// account is verified, and the verification URL it carries.
func AccountVerificationRequired(err error) (verifyURL string, ok bool) {
	st, valid := statusFromError(err)
	if !valid || st.Code() != codes.FailedPrecondition {
		return "", false
	}
	for _, detail := range st.Details() {
		info, isInfo := detail.(*errdetails.ErrorInfo)
		if isInfo && info.GetDomain() == TrustErrorDomain && info.GetReason() == AccountVerificationRequiredReason {
			return info.GetMetadata()["verify_url"], true
		}
	}
	return "", false
}
