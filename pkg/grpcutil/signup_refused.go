package grpcutil

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// SignupRefusedReason refuses a sign-up, sign-in or link by an operator's
	// block. It is also the public error code of a refused network, so the code
	// does not tell the two apart.
	SignupRefusedReason = "SIGNUP_REFUSED"
	// SignupRefusedMessage is what one service tells another. A public surface
	// shows refusal.Signup instead.
	SignupRefusedMessage = "registration is not available"

	// networkRefusedReason refuses a sign-up from a blocked or listed network.
	networkRefusedReason = "SIGNUP_NETWORK_REFUSED"
	// NetworkRefusedMessage is what one service tells another. A public surface
	// shows refusal.Network instead.
	NetworkRefusedMessage = "registration is not available from here"

	// SignupsPausedReason refuses a new account while an operator paused them.
	SignupsPausedReason = "SIGNUPS_PAUSED"
	// SignupsPausedMessage is shown as is: a pause refuses everyone alike.
	SignupsPausedMessage = "new accounts are temporarily paused; try again later or contact support"
)

var signupRefusals = map[string]string{
	SignupRefusedReason:  SignupRefusedMessage,
	networkRefusedReason: NetworkRefusedMessage,
	SignupsPausedReason:  SignupsPausedMessage,
}

// SignupRefusedError refuses a sign-up, sign-in or link. It names no entry.
func SignupRefusedError() error { return signupRefusalError(SignupRefusedReason) }

// NetworkRefusedError refuses a sign-up because of its network.
func NetworkRefusedError() error { return signupRefusalError(networkRefusedReason) }

// SignupsPausedError refuses a new account during a pause.
func SignupsPausedError() error { return signupRefusalError(SignupsPausedReason) }

func IsSignupRefused(err error) bool  { return signupRefusal(err) == SignupRefusedReason }
func IsNetworkRefused(err error) bool { return signupRefusal(err) == networkRefusedReason }
func IsSignupsPaused(err error) bool  { return signupRefusal(err) == SignupsPausedReason }

func signupRefusalError(reason string) error {
	st := status.New(codes.PermissionDenied, signupRefusals[reason])
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{Domain: botCheckErrorDomain, Reason: reason})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

func signupRefusal(err error) string {
	st, valid := statusFromError(err)
	if !valid || st.Code() != codes.PermissionDenied {
		return ""
	}
	for reason := range signupRefusals {
		if hasAuthReason(st.Err(), codes.PermissionDenied, reason) {
			return reason
		}
	}
	return ""
}
