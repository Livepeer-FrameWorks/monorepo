package resolvers

import (
	"context"
	"fmt"
	"time"

	"frameworks/api_gateway/graph/model"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	gatewaymiddleware "frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ConversationsConnection returns paginated conversations for the current tenant
func (r *Resolver) ConversationsConnection(ctx context.Context, page *model.ConnectionInput) (*model.ConversationsConnection, error) {
	if err := gatewaymiddleware.RequirePermission(ctx, "support:read"); err != nil {
		return nil, err
	}
	if r.Clients.Deckhand == nil {
		return nil, fmt.Errorf("messaging not configured")
	}

	tenantID := middleware.GetTenantID(ctx)
	if tenantID == "" {
		return &model.ConversationsConnection{
			Edges:      []*model.ConversationEdge{},
			PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
			TotalCount: 0,
		}, nil
	}

	first, after := connectionPageSize(page), ""
	if page != nil && page.After != nil {
		after = *page.After
	}

	resp, err := r.Clients.Deckhand.ListConversations(ctx, tenantID, after, first)
	if err != nil {
		return nil, fmt.Errorf("failed to list conversations: %w", err)
	}

	edges := make([]*model.ConversationEdge, len(resp.Conversations))
	for i, conv := range resp.Conversations {
		edges[i] = &model.ConversationEdge{
			Node:   protoConversationToModel(conv),
			Cursor: conv.Id,
		}
	}
	// Deckhand reads on from the conversation it names, which need not be the
	// last one of the page.
	pageInfo := &model.PageInfo{HasNextPage: resp.HasMore, HasPreviousPage: after != ""}
	if len(edges) > 0 {
		pageInfo.StartCursor, pageInfo.EndCursor = &edges[0].Cursor, &resp.EndCursor
	}

	return &model.ConversationsConnection{
		Edges:      edges,
		PageInfo:   pageInfo,
		TotalCount: int(resp.TotalCount),
	}, nil
}

// Conversation returns a single conversation by ID
func (r *Resolver) Conversation(ctx context.Context, id string) (*model.Conversation, error) {
	if err := gatewaymiddleware.RequirePermission(ctx, "support:read"); err != nil {
		return nil, err
	}
	if r.Clients.Deckhand == nil {
		return nil, fmt.Errorf("messaging not configured")
	}

	// Decode global ID to get the conversation ID
	convID := id
	if typ, rawID, ok := globalid.Decode(id); ok && typ == globalid.TypeConversation {
		convID = rawID
	}

	conv, err := r.Clients.Deckhand.GetConversation(ctx, convID)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get conversation: %w", err)
	}

	return protoConversationToModel(conv), nil
}

// connectionPageSize is the number of items a connection request asks for, 50
// without a number and at most 500.
func connectionPageSize(page *model.ConnectionInput) int32 {
	size := 50
	if page != nil {
		if page.Last != nil {
			size = *page.Last
		} else if page.First != nil {
			size = *page.First
		}
	}
	return int32(min(max(size, 1), 500))
}

// MessagesConnection returns the newest messages of a conversation, oldest
// first, or the newest before a cursor.
func (r *Resolver) MessagesConnection(ctx context.Context, conversationID string, page *model.ConnectionInput) (*model.MessagesConnection, error) {
	if err := gatewaymiddleware.RequirePermission(ctx, "support:read"); err != nil {
		return nil, err
	}
	if r.Clients.Deckhand == nil {
		return nil, fmt.Errorf("messaging not configured")
	}

	// Decode global ID if needed
	convID := conversationID
	if typ, rawID, ok := globalid.Decode(conversationID); ok && typ == globalid.TypeConversation {
		convID = rawID
	}

	before := ""
	if page != nil && page.Before != nil {
		before = *page.Before
	}

	resp, err := r.Clients.Deckhand.ListMessages(ctx, convID, before, connectionPageSize(page))
	if err != nil {
		return nil, fmt.Errorf("failed to list messages: %w", err)
	}

	edges := make([]*model.MessageEdge, len(resp.Messages))
	for i, msg := range resp.Messages {
		edges[i] = &model.MessageEdge{
			Node:   protoMessageToModel(msg),
			Cursor: msg.Id,
		}
	}
	pageInfo := &model.PageInfo{HasNextPage: before != "", HasPreviousPage: resp.HasMore}
	if len(edges) > 0 {
		pageInfo.StartCursor, pageInfo.EndCursor = &edges[0].Cursor, &edges[len(edges)-1].Cursor
	}

	return &model.MessagesConnection{
		Edges:      edges,
		PageInfo:   pageInfo,
		TotalCount: int(resp.TotalCount),
	}, nil
}

// MessageByID returns a single message by conversation and message ID.
func (r *Resolver) MessageByID(ctx context.Context, conversationID string, messageID string) (*model.Message, error) {
	if r.Clients.Deckhand == nil {
		return nil, fmt.Errorf("messaging not configured")
	}

	convID := conversationID
	if typ, rawID, ok := globalid.Decode(conversationID); ok && typ == globalid.TypeConversation {
		convID = rawID
	}

	before := ""
	for {
		resp, err := r.Clients.Deckhand.ListMessages(ctx, convID, before, 500)
		if err != nil {
			return nil, fmt.Errorf("failed to list messages: %w", err)
		}
		for _, msg := range resp.Messages {
			if msg.Id == messageID {
				return protoMessageToModel(msg), nil
			}
		}
		if !resp.HasMore || len(resp.Messages) == 0 {
			return nil, nil
		}
		before = resp.Messages[0].Id
	}
}

// CreateConversation creates a new support conversation
func (r *Resolver) CreateConversation(ctx context.Context, input model.CreateConversationInput) (model.CreateConversationResult, error) {
	if err := gatewaymiddleware.RequirePermission(ctx, "support:write"); err != nil {
		return nil, err
	}
	if gatewaymiddleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Support messaging")
	}
	if r.Clients.Deckhand == nil {
		return &model.ValidationError{
			Message: "Messaging not configured",
			Code:    strPtr("MESSAGING_DISABLED"),
		}, nil
	}

	subject := ""
	if input.Subject != nil {
		subject = *input.Subject
	}

	customAttrs := make(map[string]string)
	if input.PageURL != nil {
		customAttrs["page_url"] = *input.PageURL
	}

	conv, err := r.Clients.Deckhand.CreateConversation(ctx, subject, input.Message, customAttrs)
	if err != nil {
		r.Logger.WithError(err).WithField("request_id", ctxkeys.GetRequestID(ctx)).Log(gatewayerrors.LogLevel(err), "Failed to create conversation")
		if refusal, message, refused := grpcutil.UsageRefusalState(err); refused {
			return &model.ValidationError{Message: message, Code: strPtr(string(refusal))}, nil
		}
		return &model.ValidationError{
			Message: gatewayerrors.WithReference("Failed to create conversation", gatewayerrors.Reference(ctx, err)),
			Code:    strPtr("CREATE_FAILED"),
		}, nil
	}

	return protoConversationToModel(conv), nil
}

// SendMessage sends a message in a conversation
func (r *Resolver) SendMessage(ctx context.Context, input model.SendMessageInput) (model.SendMessageResult, error) {
	if err := gatewaymiddleware.RequirePermission(ctx, "support:write"); err != nil {
		return nil, err
	}
	if gatewaymiddleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Support messaging")
	}
	if r.Clients.Deckhand == nil {
		return &model.ValidationError{
			Message: "Messaging not configured",
			Code:    strPtr("MESSAGING_DISABLED"),
		}, nil
	}

	// Decode global ID if needed
	convID := input.ConversationID
	if typ, rawID, ok := globalid.Decode(input.ConversationID); ok && typ == globalid.TypeConversation {
		convID = rawID
	}

	msg, err := r.Clients.Deckhand.SendMessage(ctx, convID, input.Content)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
			return &model.NotFoundError{
				Message:      "Conversation not found",
				Code:         strPtr("NOT_FOUND"),
				ResourceType: "Conversation",
				ResourceID:   input.ConversationID,
			}, nil
		}
		r.Logger.WithError(err).WithField("request_id", ctxkeys.GetRequestID(ctx)).Log(gatewayerrors.LogLevel(err), "Failed to send message")
		if refusal, message, refused := grpcutil.UsageRefusalState(err); refused {
			return &model.ValidationError{Message: message, Code: strPtr(string(refusal))}, nil
		}
		return &model.ValidationError{
			Message: gatewayerrors.WithReference("Failed to send message", gatewayerrors.Reference(ctx, err)),
			Code:    strPtr("SEND_FAILED"),
		}, nil
	}

	return protoMessageToModel(msg), nil
}

// protoConversationToModel converts a proto Conversation to a GraphQL model
func protoConversationToModel(conv *deckhandpb.DeckhandConversation) *model.Conversation {
	result := &model.Conversation{
		ID:          globalid.Encode(globalid.TypeConversation, conv.Id),
		Status:      conv.Status,
		UnreadCount: int(conv.UnreadCount),
	}

	if conv.Subject != "" {
		result.Subject = &conv.Subject
	}

	// Timestamps
	if conv.CreatedAt != nil {
		result.CreatedAt = conv.CreatedAt.AsTime()
	}
	if conv.UpdatedAt != nil {
		result.UpdatedAt = conv.UpdatedAt.AsTime()
	}

	// Last message
	if conv.LastMessage != nil {
		result.LastMessage = protoMessageToModel(conv.LastMessage)
	}

	return result
}

// protoMessageToModel converts a proto Message to a GraphQL model
func protoMessageToModel(msg *deckhandpb.DeckhandMessage) *model.Message {
	result := &model.Message{
		ID:             globalid.EncodeComposite(globalid.TypeMessage, msg.ConversationId, msg.Id),
		ConversationID: globalid.Encode(globalid.TypeConversation, msg.ConversationId),
		Content:        msg.Content,
		Sender:         msg.Sender,
	}

	// Timestamp
	if msg.CreatedAt != nil {
		result.CreatedAt = msg.CreatedAt.AsTime()
	} else {
		result.CreatedAt = time.Now()
	}

	return result
}
