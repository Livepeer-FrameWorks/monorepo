package grpc

import (
	"context"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// enqueueOperatorActionTx writes one operator_action event in the transaction
// of the change it describes. The published event has no envelope tenant, so
// it stays out of the affected account's own event streams; the outbox row
// itself, whose tenant column is required, belongs to the system tenant.
func (s *CommodoreServer) enqueueOperatorActionTx(ctx context.Context, exec commodoredb.DBTX, resourceType, resourceID string, action *ipcpb.OperatorActionEvent) error {
	if ctxkeys.IsDemoMode(ctx) {
		return nil
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	event := &ipcpb.ServiceEvent{
		EventId: id.String(), EventType: serviceevents.OperatorAction, Source: commodoreEventSource, Timestamp: timestamppb.Now(),
		UserId: middleware.GetUserID(ctx), ResourceType: resourceType, ResourceId: resourceID,
		Payload: &ipcpb.ServiceEvent_OperatorActionEvent{OperatorActionEvent: action},
	}
	payload, err := protojson.Marshal(event)
	if err != nil {
		return err
	}
	_, err = commodoredb.New(exec).EnqueueServiceEvent(ctx, commodoredb.EnqueueServiceEventParams{
		EventID: event.GetEventId(), EventType: event.GetEventType(), TenantID: s.systemTenantID.String(), UserID: event.GetUserId(),
		ResourceType: resourceType, ResourceID: resourceID, Payload: string(payload),
	})
	return err
}
