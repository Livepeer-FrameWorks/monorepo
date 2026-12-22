package grpcutil

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// AccountSuspendedReason refuses an action of a tenant that a platform
	// operator suspended. It is also the public error code.
	AccountSuspendedReason = "ACCOUNT_SUSPENDED"
	// AccountSuspendedMessage is what one service tells another. A public
	// surface shows refusal.Suspended instead. Payment does not lift an operator
	// suspension, so it names no payment.
	AccountSuspendedMessage = "This account is suspended. Contact support."
	// AccountInactiveReason refuses a deactivated user of an account that is
	// not suspended. It is also the public error code.
	AccountInactiveReason = "ACCOUNT_INACTIVE"
	// AccountDeactivatedMessage is the text of a refused sign-in or credential
	// whose user is not active.
	AccountDeactivatedMessage = "account deactivated"
)

// AccountSuspendedError refuses an action because a platform operator
// suspended the tenant.
func AccountSuspendedError() error {
	st := status.New(codes.PermissionDenied, AccountSuspendedMessage)
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{Domain: TrustErrorDomain, Reason: AccountSuspendedReason})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// IsAccountSuspended reports whether err refuses an action because a platform
// operator suspended the tenant.
func IsAccountSuspended(err error) bool {
	st, valid := statusFromError(err)
	if !valid || st.Code() != codes.PermissionDenied {
		return false
	}
	for _, detail := range st.Details() {
		info, isInfo := detail.(*errdetails.ErrorInfo)
		if isInfo && info.GetDomain() == TrustErrorDomain && info.GetReason() == AccountSuspendedReason {
			return true
		}
	}
	return false
}

// AccountDeactivatedError refuses a proven credential of a deactivated user.
// It is returned only after the credential was checked.
func AccountDeactivatedError() error {
	return refusedSignInError(AccountDeactivatedMessage, AccountInactiveReason)
}

// AccountSuspendedSignInError refuses a proven credential of an account that a
// platform operator suspended. It is returned only after the credential was
// checked.
func AccountSuspendedSignInError() error {
	return refusedSignInError(AccountSuspendedMessage, AccountSuspendedReason)
}

func refusedSignInError(message, reason string) error {
	st := status.New(codes.Unauthenticated, message)
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: reason})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// IsAccountDeactivated reports whether err is AccountDeactivatedError, before
// or after SanitizeError.
func IsAccountDeactivated(err error) bool { return isRefusedSignIn(err, AccountInactiveReason) }

// IsSuspendedSignIn reports whether err is AccountSuspendedSignInError, before
// or after SanitizeError.
func IsSuspendedSignIn(err error) bool { return isRefusedSignIn(err, AccountSuspendedReason) }

func isRefusedSignIn(err error, reason string) bool {
	st, valid := statusFromError(err)
	return valid && hasAuthReason(st.Err(), codes.Unauthenticated, reason)
}
