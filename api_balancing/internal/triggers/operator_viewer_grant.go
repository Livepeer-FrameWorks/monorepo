package triggers

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

var operatorViewerGrantSecret atomic.Pointer[[]byte]

// SetOperatorViewerGrantSecret installs the platform JWT secret that signs
// operator viewer grants. Without it no grant is accepted.
func SetOperatorViewerGrantSecret(secret []byte) {
	if len(secret) == 0 {
		operatorViewerGrantSecret.Store(nil)
		return
	}
	copied := append([]byte(nil), secret...)
	operatorViewerGrantSecret.Store(&copied)
}

// OperatorViewerGrantAllows reports whether token is an operator viewer grant
// for artifactHash. A grant admits the viewer before the content's own
// playback policy, so an operator verifies a protected asset end to end
// without the tenant's signing key. Each admission is logged with the
// operator who was granted it.
func OperatorViewerGrantAllows(logger logging.Logger, token, artifactHash, sessionID string) bool {
	secret := operatorViewerGrantSecret.Load()
	if secret == nil || token == "" || artifactHash == "" {
		return false
	}
	claims, err := auth.ValidateOperatorViewerGrant(token, *secret, artifactHash)
	if err != nil {
		return false
	}
	if logger != nil {
		logger.WithFields(logging.Fields{
			"artifact_hash":    artifactHash,
			"tenant_id":        claims.ContentTenant,
			"operator_user_id": claims.OperatorID,
			"grant_id":         claims.ID,
			"session_id":       sessionID,
		}).Info("Operator viewer grant admitted playback")
	}
	return true
}

// IssueOperatorViewerGrant signs a grant for artifactHash with the installed
// secret.
func IssueOperatorViewerGrant(artifactHash, contentTenantID, operatorUserID string) (string, time.Time, error) {
	secret := operatorViewerGrantSecret.Load()
	if secret == nil {
		return "", time.Time{}, errors.New("operator viewer grants are not configured")
	}
	return auth.GenerateOperatorViewerGrant(artifactHash, contentTenantID, operatorUserID, 0, *secret)
}
