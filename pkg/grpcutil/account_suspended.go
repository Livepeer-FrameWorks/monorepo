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
