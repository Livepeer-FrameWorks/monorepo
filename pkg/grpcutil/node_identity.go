package grpcutil

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	nodeIdentityKeyMismatchReason      = "NODE_IDENTITY_KEY_MISMATCH"
	nodeIdentityRotationRequiredReason = "NODE_IDENTITY_ROTATION_REQUIRED"

	// NodeIdentityKeyMismatchMessage refuses a node key other than the one
	// enrolled for the fingerprint.
	NodeIdentityKeyMismatchMessage = "node identity key does not match enrolled fingerprint"
	// NodeIdentityRotationRequiredMessage refuses an enrollment that would
	// replace a node's key without asking for it.
	NodeIdentityRotationRequiredMessage = "node identity key does not match enrollment; explicit rotation is required"
)

// nodeIdentityRefusals are the PermissionDenied texts Foghorn reads to choose
// between key rotation and a final refusal, so SanitizeError keeps them.
var nodeIdentityRefusals = map[string]string{
	nodeIdentityKeyMismatchReason:      NodeIdentityKeyMismatchMessage,
	nodeIdentityRotationRequiredReason: NodeIdentityRotationRequiredMessage,
}

// NodeIdentityKeyMismatchError is Quartermaster's refusal of a node key that is
// not the one enrolled for the fingerprint.
func NodeIdentityKeyMismatchError() error {
	return nodeIdentityRefusalError(nodeIdentityKeyMismatchReason)
}

// NodeIdentityRotationRequiredError is Quartermaster's refusal of an enrollment
// that changes a node's key without requesting rotation.
func NodeIdentityRotationRequiredError() error {
	return nodeIdentityRefusalError(nodeIdentityRotationRequiredReason)
}

func nodeIdentityRefusalError(reason string) error {
	st := status.New(codes.PermissionDenied, nodeIdentityRefusals[reason])
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{Domain: BootstrapErrorDomain, Reason: reason})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

func nodeIdentityRefusal(st *status.Status) string {
	if st.Code() != codes.PermissionDenied {
		return ""
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == BootstrapErrorDomain {
			if _, known := nodeIdentityRefusals[info.GetReason()]; known {
				return info.GetReason()
			}
		}
	}
	return ""
}
