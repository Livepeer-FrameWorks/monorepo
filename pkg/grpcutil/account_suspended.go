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
	// AccountSuspendedMessage is the public text of the refusal. Payment does
	// not lift an operator suspension, so it names no payment.
	AccountSuspendedMessage = "This account is suspended. Contact support."
	// AccountDeactivatedMessage is the text of a refused sign-in or credential
	// whose user or tenant is not active.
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

// AccountDeactivatedError refuses a proven credential whose user or tenant is
// not active. It is returned only after the credential was checked.
func AccountDeactivatedError() error {
	st := status.New(codes.Unauthenticated, AccountDeactivatedMessage)
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: AccountSuspendedReason})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// IsAccountDeactivated reports whether err is AccountDeactivatedError, before
// or after SanitizeError.
func IsAccountDeactivated(err error) bool {
	st, valid := statusFromError(err)
	return valid && hasAuthReason(st.Err(), codes.Unauthenticated, AccountSuspendedReason)
}
