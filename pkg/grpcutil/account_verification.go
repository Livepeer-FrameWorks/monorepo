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
	// account may not take: restreaming, using a pull source or
	// importing a video.
	AccountVerificationRequiredReason = "ACCOUNT_VERIFICATION_REQUIRED"
	// TenantUnverifiedPlaybackReason is the machine-readable reason media
	// playback refusals carry for an unverified tenant's public viewers.
	TenantUnverifiedPlaybackReason = "tenant_unverified"
	// AccountVerificationPath is the web application's verification page.
	AccountVerificationPath = "/account/verify"
)

// VerifiedAction is what an unverified account may not do yet.
type VerifiedAction string

const (
	// VerifiedRestream is sending a stream on to a restream target.
	VerifiedRestream VerifiedAction = "restream to other platforms"
	// VerifiedPullSource is ingesting from a pull source.
	VerifiedPullSource VerifiedAction = "use a pull source"
	// VerifiedImport is importing a video from a URL.
	VerifiedImport VerifiedAction = "import videos from a URL"
)

// AccountVerificationMessage is the public text of the refusal of action.
func AccountVerificationMessage(action VerifiedAction) string {
	return "Verify your account (add a card with no charge, or top up) to " + string(action) + "."
}

// AccountVerificationURL joins the web application's public URL and the
// verification page; it is empty when the web application URL is unknown.
func AccountVerificationURL(webappPublicURL string) string {
	base := strings.TrimRight(strings.TrimSpace(webappPublicURL), "/")
	if base == "" {
		return ""
	}
	return base + AccountVerificationPath
}

// AccountVerificationRequiredError refuses action until the account is
// verified. verifyURL, when known, is where the owner verifies.
func AccountVerificationRequiredError(action VerifiedAction, verifyURL string) error {
	message := AccountVerificationMessage(action)
	st := status.New(codes.FailedPrecondition, message)
	metadata := map[string]string{"public_message": message}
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
// account is verified, with the public message and the verification URL it
// carries.
func AccountVerificationRequired(err error) (message, verifyURL string, ok bool) {
	st, valid := statusFromError(err)
	if !valid || st.Code() != codes.FailedPrecondition {
		return "", "", false
	}
	for _, detail := range st.Details() {
		info, isInfo := detail.(*errdetails.ErrorInfo)
		if isInfo && info.GetDomain() == TrustErrorDomain && info.GetReason() == AccountVerificationRequiredReason {
			return info.GetMetadata()["public_message"], info.GetMetadata()["verify_url"], true
		}
	}
	return "", "", false
}
