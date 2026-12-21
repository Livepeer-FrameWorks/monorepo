package grpcserver

import (
	"context"
	"net/url"
	"strings"
	"time"

	"frameworks/api_webhooks/internal/ledger"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Server) DiagnoseWebhookFleet(ctx context.Context, req *bosunpb.DiagnoseWebhookFleetRequest) (*bosunpb.DiagnoseWebhookFleetResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	seconds := req.GetWindowSeconds()
	if seconds < 1 || seconds > int64(7*24*time.Hour/time.Second) {
		return nil, status.Error(codes.InvalidArgument, "webhook window must be between 1 second and 7 days")
	}
	if s.Store == nil || s.Store.DB == nil {
		return nil, status.Error(codes.Unavailable, "webhook ledger unavailable")
	}
	now := time.Now().UTC()
	health, err := s.Store.DeliveryHealth(ctx, now, now.Add(-time.Duration(seconds)*time.Second))
	if err != nil {
		return nil, status.Error(codes.Unavailable, "could not read webhook ledger health")
	}
	return &bosunpb.DiagnoseWebhookFleetResponse{PendingRetries: health.PendingRetries,
		OldestRetrySeconds: health.OldestRetrySeconds, DeliveriesFailed: health.Failed, DeliveriesSucceeded: health.Succeeded}, nil
}

func (s *Server) DiagnoseWebhooks(ctx context.Context, req *bosunpb.DiagnoseWebhooksRequest) (*bosunpb.DiagnoseWebhooksResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	endpoints, err := s.Store.ListEndpoints(ctx, tenant.String())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read webhook endpoints: %v", err)
	}
	pending, err := s.Store.PendingDeliveries(ctx, tenant.String())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "count pending webhook deliveries: %v", err)
	}
	history, err := s.Store.OperatorHistory(ctx, tenant.String())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read webhook operator history: %v", err)
	}
	out := &bosunpb.DiagnoseWebhooksResponse{TenantId: tenant.String()}
	for _, entry := range history {
		out.OperatorHistory = append(out.OperatorHistory, &bosunpb.WebhookOperatorAuditEntry{
			Id: entry.ID, ActorUserId: entry.ActorUserID, EndpointId: entry.EndpointID, Action: entry.Action, Reason: entry.Reason,
			CreatedAt: timestamppb.New(entry.CreatedAt),
		})
	}
	for _, ep := range endpoints {
		deliveries, total, err := s.Store.ListDeliveries(ctx, tenant.String(), ledger.DeliveryFilter{EndpointID: ep.ID, Limit: 20})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "read webhook deliveries: %v", err)
		}
		if len(deliveries) > 20 {
			deliveries = deliveries[:20]
		}
		endpoint := endpointProto(ep)
		// Endpoint URLs can contain signing tokens unrelated to Bosun's own secret.
		endpoint.Url = diagnosticEndpointURL(endpoint.Url)
		endpoint.Description = ""
		item := &bosunpb.WebhookEndpointDiagnosis{Endpoint: endpoint, DeliveryCount: int32(total), PendingDeliveries: int32(pending[ep.ID])}
		for _, d := range deliveries {
			item.Deliveries = append(item.Deliveries, deliveryProto(d))
		}
		out.Endpoints = append(out.Endpoints, item)
	}
	return out, nil
}

// AdminDisableTenantWebhookEndpoint disables one endpoint of the named tenant,
// so none of its queued deliveries is sent.
func (s *Server) AdminDisableTenantWebhookEndpoint(ctx context.Context, req *bosunpb.AdminDisableTenantWebhookEndpointRequest) (*bosunpb.AdminDisableTenantWebhookEndpointResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	endpoint, err := uuid.Parse(strings.TrimSpace(req.GetEndpointId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "endpoint_id must be a UUID")
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	result, err := s.Store.DisableEndpointByOperator(ctx, tenant.String(), endpoint.String(), middleware.GetUserID(ctx), reason)
	if err != nil {
		return nil, s.toStatus(err)
	}
	return &bosunpb.AdminDisableTenantWebhookEndpointResponse{
		TenantId: tenant.String(), EndpointId: endpoint.String(), Changed: result.Changed, SkippedDeliveries: int32(result.Skipped),
	}, nil
}

func diagnosticEndpointURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
		return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	}
	return "[invalid URL]"
}
