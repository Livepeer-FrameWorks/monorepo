package grpc

import (
	"context"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const defaultUnsubscribedClusterBillingLimit = 500

// AdminListUnsubscribedClusterBilling lists the cluster subscriptions Purser
// still bills although Quartermaster no longer gives the tenant access to the
// cluster. Before the gateway cancelled Purser billing ahead of removing
// access, an unsubscribe reached only Quartermaster, so those tenants kept
// being billed. Each tenant's access is read once from Quartermaster; a tenant
// whose access cannot be read is reported as unchecked instead of being left
// out. Nothing is written in either service.
func (s *PurserServer) AdminListUnsubscribedClusterBilling(ctx context.Context, req *purserpb.AdminListUnsubscribedClusterBillingRequest) (*purserpb.AdminListUnsubscribedClusterBillingResponse, error) {
	limit := req.GetLimit()
	if limit < 0 {
		return nil, status.Error(codes.InvalidArgument, "limit must not be negative")
	}
	if limit == 0 {
		limit = defaultUnsubscribedClusterBillingLimit
	}
	if s.quartermasterClient == nil {
		return nil, status.Error(codes.Unavailable, "quartermaster client unavailable; cluster access cannot be compared")
	}
	rows, err := purserdb.New(s.db).ListBilledClusterSubscriptions(ctx, limit+1)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list billed cluster subscriptions: %v", err)
	}
	resp := &purserpb.AdminListUnsubscribedClusterBillingResponse{}
	if len(rows) > int(limit) {
		rows, resp.Truncated = rows[:limit], true
	}

	type accessState struct {
		read   bool
		active map[string]bool
	}
	tenants := map[string]*accessState{}
	for _, row := range rows {
		access := tenants[row.TenantID]
		if access == nil {
			access = &accessState{}
			tenants[row.TenantID] = access
			listed, listErr := s.quartermasterClient.ListTenantClusterAccess(ctx, row.TenantID)
			if listErr != nil {
				s.logger.WithError(listErr).WithField("tenant_id", row.TenantID).Warn("Cluster access unreadable; billed cluster subscriptions left unchecked")
				resp.UncheckedTenantIds = append(resp.UncheckedTenantIds, row.TenantID)
			} else {
				access.read = true
				access.active = map[string]bool{}
				for _, entry := range listed.GetRows() {
					access.active[entry.GetClusterId()] = entry.GetIsActive()
				}
			}
		}
		if !access.read {
			continue
		}
		resp.Checked++
		active, known := access.active[row.ClusterID]
		if active {
			continue
		}
		state := "inactive"
		if !known {
			state = "no_access"
		}
		resp.Subscriptions = append(resp.Subscriptions, &purserpb.UnsubscribedClusterBilling{
			TenantId: row.TenantID, ClusterId: row.ClusterID, SubscriptionStatus: row.Status, AccessState: state,
			StripeSubscriptionId: row.StripeSubscriptionID,
			ActivatedAt:          timestamppb.New(row.ActivatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt),
		})
	}
	s.logger.WithFields(logging.Fields{
		"operator":     middleware.GetUserID(ctx),
		"checked":      resp.GetChecked(),
		"unsubscribed": len(resp.GetSubscriptions()),
		"unchecked":    len(resp.GetUncheckedTenantIds()),
		"truncated":    resp.GetTruncated(),
	}).Info("Listed cluster billing without cluster access")
	return resp, nil
}
