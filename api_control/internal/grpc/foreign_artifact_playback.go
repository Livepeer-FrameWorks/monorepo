package grpc

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// foreignArtifactPlayback is what a user token learns about another tenant's
// artifact by its hash: the owner and the public playback ID, both of which
// ResolvePlaybackID tells every caller. A v0.3.24 gateway looks hashes up with
// the viewer's token and cannot play the artifact without them. The owner is
// empty when no artifact has the hash.
func (s *CommodoreServer) foreignArtifactPlayback(ctx context.Context, method string, lookup func() (tenantID, playbackID string, err error)) (tenantID, playbackID string, err error) {
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		tenantID, playbackID, queryErr = lookup()
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		s.logger.WithError(err).WithField("method", method).Error("Database error resolving another tenant's artifact hash")
		return "", "", status.Errorf(codes.Internal, "database error: %v", err)
	}
	if s.metrics != nil && s.metrics.ForeignTenantCompatReads != nil {
		s.metrics.ForeignTenantCompatReads.WithLabelValues(method).Inc()
	}
	s.logger.WithFields(logging.Fields{
		"method": method, "tenant_id": ctxkeys.GetTenantID(ctx), "requested_tenant_id": tenantID, "auth_type": ctxkeys.GetAuthType(ctx),
	}).Warn("Answered a user token about another tenant for a gateway of the previous release")
	return tenantID, playbackID, nil
}
