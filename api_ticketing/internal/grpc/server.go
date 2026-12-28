package grpc

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"frameworks/api_ticketing/internal/chatwoot"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ServerMetrics holds Prometheus metrics for the gRPC server
type ServerMetrics struct {
	GRPCRequests *prometheus.CounterVec
	GRPCDuration *prometheus.HistogramVec
}

// Config holds configuration for the gRPC server
type Config struct {
	Logger          logging.Logger
	Metrics         *ServerMetrics
	ChatwootBaseURL string
	ChatwootToken   string
	ChatwootAccount int
	ChatwootInbox   int
	Quartermaster   *qmclient.GRPCClient
	Purser          *purserclient.GRPCClient
}

// Server implements the DeckhandService gRPC server
type Server struct {
	deckhandpb.UnimplementedDeckhandServiceServer
	logger        logging.Logger
	metrics       *ServerMetrics
	chatwoot      *chatwoot.Client
	quartermaster *qmclient.GRPCClient
	purser        *purserclient.GRPCClient
	opened        *supportBudget
	sent          *supportBudget
}

// NewServer creates a new Deckhand gRPC server
func NewServer(cfg Config) *Server {
	return &Server{
		logger:  cfg.Logger,
		metrics: cfg.Metrics,
		chatwoot: chatwoot.NewClient(chatwoot.Config{
			BaseURL:   cfg.ChatwootBaseURL,
			APIToken:  cfg.ChatwootToken,
			AccountID: cfg.ChatwootAccount,
			InboxID:   cfg.ChatwootInbox,
		}),
		quartermaster: cfg.Quartermaster,
		purser:        cfg.Purser,
		opened:        newSupportBudget(conversationsPerWindow),
		sent:          newSupportBudget(messagesPerWindow),
	}
}

// ListConversations returns all conversations for the authenticated tenant
func (s *Server) ListConversations(ctx context.Context, req *deckhandpb.ListConversationsRequest) (*deckhandpb.ListConversationsResponse, error) {
	start := time.Now()
	defer func() {
		s.metrics.GRPCDuration.WithLabelValues("ListConversations").Observe(time.Since(start).Seconds())
	}()

	tenantID, err := callerTenant(ctx, req.GetTenantId())
	if err != nil {
		s.metrics.GRPCRequests.WithLabelValues("ListConversations", "error").Inc()
		return nil, err
	}
	if s.logger != nil {
		s.logger.WithField("tenant_id", tenantID).
			WithField("after", req.GetAfter()).
			WithField("per_page", req.GetPerPage()).
			Info("Deckhand conversation list started")
	}

	convs, err := s.tenantConversations(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to list conversations")
		s.metrics.GRPCRequests.WithLabelValues("ListConversations", "error").Inc()
		return nil, status.Error(codes.Internal, "failed to list conversations")
	}
	resp := &deckhandpb.ListConversationsResponse{TotalCount: int32(len(convs))}
	if after := req.GetAfter(); after != "" {
		last := slices.IndexFunc(convs, func(conv chatwoot.Conversation) bool { return strconv.FormatInt(conv.ID, 10) == after })
		if last < 0 {
			s.metrics.GRPCRequests.WithLabelValues("ListConversations", "error").Inc()
			return nil, status.Error(codes.InvalidArgument, "after is not a conversation of this account")
		}
		convs = convs[last+1:]
	}
	if perPage := pageSize(req.GetPerPage(), maxConversationPage); len(convs) > perPage {
		convs, resp.HasMore = convs[:perPage], true
	}
	if len(convs) > 0 {
		resp.EndCursor = strconv.FormatInt(convs[len(convs)-1].ID, 10)
	}
	resp.Conversations = make([]*deckhandpb.DeckhandConversation, 0, len(convs))
	for _, conv := range convs {
		resp.Conversations = append(resp.Conversations, s.customerConversation(ctx, &conv))
	}
	// Chatwoot orders by last activity, which notes and activity messages also
	// move. Only a page's own conversations are put in the order the customer
	// sees, because that reads the messages of each of them.
	slices.SortStableFunc(resp.Conversations, func(a, b *deckhandpb.DeckhandConversation) int {
		return b.GetUpdatedAt().AsTime().Compare(a.GetUpdatedAt().AsTime())
	})

	s.logger.WithField("tenant_id", tenantID).
		WithField("result_count", len(resp.GetConversations())).
		WithField("total_count", resp.GetTotalCount()).
		WithField("duration_ms", time.Since(start).Milliseconds()).
		Info("Deckhand conversation list completed")
	s.metrics.GRPCRequests.WithLabelValues("ListConversations", "ok").Inc()
	return resp, nil
}

// SearchConversations searches conversations for the authenticated tenant.
func (s *Server) SearchConversations(ctx context.Context, req *deckhandpb.SearchConversationsRequest) (*deckhandpb.SearchConversationsResponse, error) {
	start := time.Now()
	defer func() {
		s.metrics.GRPCDuration.WithLabelValues("SearchConversations").Observe(time.Since(start).Seconds())
	}()

	tenantID, err := callerTenant(ctx, req.GetTenantId())
	if err != nil {
		s.metrics.GRPCRequests.WithLabelValues("SearchConversations", "error").Inc()
		return nil, err
	}

	query := strings.TrimSpace(req.GetQuery())
	if query == "" {
		s.metrics.GRPCRequests.WithLabelValues("SearchConversations", "error").Inc()
		return nil, status.Error(codes.InvalidArgument, "query required")
	}

	page := int(req.GetPage())
	if page < 1 {
		page = 1
	}
	perPage := int(req.GetPerPage())
	if perPage < 1 {
		perPage = 20
	}
	if perPage > 100 {
		perPage = 100
	}

	if s.logger != nil {
		s.logger.WithField("tenant_id", tenantID).
			WithField("query", query).
			WithField("page", page).
			WithField("per_page", perPage).
			Info("Deckhand conversation search started")
	}

	matches, err := s.searchTenantConversations(ctx, tenantID, query, page*perPage)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to search conversations")
		s.metrics.GRPCRequests.WithLabelValues("SearchConversations", "error").Inc()
		return nil, status.Error(codes.Internal, "failed to search conversations")
	}
	matches = matches[min((page-1)*perPage, len(matches)):min(page*perPage, len(matches))]
	results := make([]*deckhandpb.DeckhandConversation, 0, len(matches))
	for _, conv := range matches {
		results = append(results, s.customerConversation(ctx, &conv))
	}

	s.logger.WithField("tenant_id", tenantID).
		WithField("query", query).
		WithField("result_count", len(results)).
		WithField("duration_ms", time.Since(start).Milliseconds()).
		Info("Deckhand conversation search completed")
	s.metrics.GRPCRequests.WithLabelValues("SearchConversations", "ok").Inc()
	return &deckhandpb.SearchConversationsResponse{
		Conversations: results,
		TotalCount:    int32(len(results)),
	}, nil
}

// GetConversation returns a single conversation by ID
func (s *Server) GetConversation(ctx context.Context, req *deckhandpb.GetConversationRequest) (*deckhandpb.DeckhandConversation, error) {
	start := time.Now()
	defer func() {
		s.metrics.GRPCDuration.WithLabelValues("GetConversation").Observe(time.Since(start).Seconds())
	}()

	convID, err := strconv.ParseInt(req.GetConversationId(), 10, 64)
	if err != nil {
		s.metrics.GRPCRequests.WithLabelValues("GetConversation", "error").Inc()
		return nil, status.Error(codes.InvalidArgument, "invalid conversation_id")
	}

	conv, err := s.ownConversation(ctx, convID)
	if err != nil {
		s.metrics.GRPCRequests.WithLabelValues("GetConversation", ownConversationResult(err)).Inc()
		return nil, err
	}

	s.metrics.GRPCRequests.WithLabelValues("GetConversation", "ok").Inc()
	return s.customerConversation(ctx, conv), nil
}

// CreateConversation creates a new conversation
func (s *Server) CreateConversation(ctx context.Context, req *deckhandpb.CreateConversationRequest) (*deckhandpb.DeckhandConversation, error) {
	start := time.Now()
	defer func() {
		s.metrics.GRPCDuration.WithLabelValues("CreateConversation").Observe(time.Since(start).Seconds())
	}()

	tenantID := middleware.GetTenantID(ctx)
	if tenantID == "" {
		s.metrics.GRPCRequests.WithLabelValues("CreateConversation", "error").Inc()
		return nil, status.Error(codes.InvalidArgument, "tenant_id required in context")
	}

	if err := checkLengths(req.GetSubject(), req.GetInitialMessage()); err != nil {
		s.metrics.GRPCRequests.WithLabelValues("CreateConversation", "error").Inc()
		return nil, err
	}
	if !s.opened.take(tenantID, time.Now()) {
		s.metrics.GRPCRequests.WithLabelValues("CreateConversation", "rate_limited").Inc()
		return nil, grpcutil.UsageRefusalError(grpcutil.SupportRateLimited, supportWindow)
	}

	// Find or create contact with tenant-enriched identity
	contactName, contactEmail := s.lookupTenantIdentity(ctx, tenantID)
	if contactName == "" {
		contactName = tenantID
	}
	contact, err := s.chatwoot.FindOrCreateContact(ctx, tenantID, contactName, contactEmail)
	if err != nil {
		s.logger.WithError(err).Error("Failed to find/create contact")
		s.metrics.GRPCRequests.WithLabelValues("CreateConversation", "error").Inc()
		return nil, status.Error(codes.Internal, "failed to create contact")
	}

	// Create conversation
	customAttrs := boundedAttributes(req.GetCustomAttributes())
	customAttrs["tenant_id"] = tenantID

	conv, err := s.chatwoot.CreateConversation(ctx, contact.ID, req.GetSubject(), customAttrs)
	if err != nil {
		s.logger.WithError(err).Error("Failed to create conversation")
		s.metrics.GRPCRequests.WithLabelValues("CreateConversation", "error").Inc()
		return nil, status.Error(codes.Internal, "failed to create conversation")
	}

	// Send initial message if provided
	if req.GetInitialMessage() != "" {
		_, err := s.chatwoot.SendMessage(ctx, conv.ID, req.GetInitialMessage(), false)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to send initial message")
			// Don't fail the whole operation
		}
	}

	s.metrics.GRPCRequests.WithLabelValues("CreateConversation", "ok").Inc()
	return s.customerConversation(ctx, conv), nil
}

const (
	defaultPageSize = 20
	// A conversation can take one more upstream request, so its pages are smaller.
	maxConversationPage = 100
	maxMessagePage      = 500
)

func pageSize(requested int32, limit int) int {
	if requested < 1 {
		return defaultPageSize
	}
	return min(int(requested), limit)
}

// ListMessages returns the newest messages of a conversation, or the newest
// before a message, oldest first.
func (s *Server) ListMessages(ctx context.Context, req *deckhandpb.ListMessagesRequest) (*deckhandpb.ListMessagesResponse, error) {
	start := time.Now()
	defer func() {
		s.metrics.GRPCDuration.WithLabelValues("ListMessages").Observe(time.Since(start).Seconds())
	}()

	convID, err := strconv.ParseInt(req.GetConversationId(), 10, 64)
	if err != nil {
		s.metrics.GRPCRequests.WithLabelValues("ListMessages", "error").Inc()
		return nil, status.Error(codes.InvalidArgument, "invalid conversation_id")
	}

	if _, err = s.ownConversation(ctx, convID); err != nil {
		s.metrics.GRPCRequests.WithLabelValues("ListMessages", ownConversationResult(err)).Inc()
		return nil, err
	}

	before := int64(0)
	if req.GetBefore() != "" {
		if before, err = strconv.ParseInt(req.GetBefore(), 10, 64); err != nil || before <= 0 {
			s.metrics.GRPCRequests.WithLabelValues("ListMessages", "error").Inc()
			return nil, status.Error(codes.InvalidArgument, "invalid before")
		}
	}

	// One message more than asked tells whether older ones exist.
	perPage := pageSize(req.GetPerPage(), maxMessagePage)
	msgs, err := s.newestCustomerMessages(ctx, convID, before, perPage+1)
	if err != nil {
		s.logger.WithError(err).Error("Failed to list messages")
		s.metrics.GRPCRequests.WithLabelValues("ListMessages", "error").Inc()
		return nil, status.Error(codes.Internal, "failed to list messages")
	}

	hasMore := len(msgs) > perPage
	if hasMore {
		msgs = msgs[len(msgs)-perPage:]
	}

	s.metrics.GRPCRequests.WithLabelValues("ListMessages", "ok").Inc()
	return &deckhandpb.ListMessagesResponse{
		Messages:   msgs,
		TotalCount: int32(len(msgs)),
		HasMore:    hasMore,
	}, nil
}

// SendMessage sends a message in a conversation
func (s *Server) SendMessage(ctx context.Context, req *deckhandpb.SendMessageRequest) (*deckhandpb.DeckhandMessage, error) {
	start := time.Now()
	defer func() {
		s.metrics.GRPCDuration.WithLabelValues("SendMessage").Observe(time.Since(start).Seconds())
	}()

	convID, err := strconv.ParseInt(req.GetConversationId(), 10, 64)
	if err != nil {
		s.metrics.GRPCRequests.WithLabelValues("SendMessage", "error").Inc()
		return nil, status.Error(codes.InvalidArgument, "invalid conversation_id")
	}

	if req.GetContent() == "" {
		s.metrics.GRPCRequests.WithLabelValues("SendMessage", "error").Inc()
		return nil, status.Error(codes.InvalidArgument, "content required")
	}
	if err = checkLengths("", req.GetContent()); err != nil {
		s.metrics.GRPCRequests.WithLabelValues("SendMessage", "error").Inc()
		return nil, err
	}
	if tenantID := middleware.GetTenantID(ctx); tenantID != "" && !s.sent.take(tenantID, time.Now()) {
		s.metrics.GRPCRequests.WithLabelValues("SendMessage", "rate_limited").Inc()
		return nil, grpcutil.UsageRefusalError(grpcutil.SupportRateLimited, supportWindow)
	}

	if _, err = s.ownConversation(ctx, convID); err != nil {
		s.metrics.GRPCRequests.WithLabelValues("SendMessage", ownConversationResult(err)).Inc()
		return nil, err
	}

	msg, err := s.chatwoot.SendMessage(ctx, convID, req.GetContent(), false)
	if err != nil {
		s.logger.WithError(err).Error("Failed to send message")
		s.metrics.GRPCRequests.WithLabelValues("SendMessage", "error").Inc()
		return nil, status.Error(codes.Internal, "failed to send message")
	}

	s.metrics.GRPCRequests.WithLabelValues("SendMessage", "ok").Inc()
	return s.chatwootMsgToProto(msg), nil
}

// chatwootConvToProto converts a Chatwoot conversation to proto
func (s *Server) chatwootConvToProto(conv *chatwoot.Conversation) *deckhandpb.DeckhandConversation {
	result := &deckhandpb.DeckhandConversation{
		Id:          fmt.Sprintf("%d", conv.ID),
		UnreadCount: int32(conv.UnreadCount),
	}

	// Map status
	switch conv.Status {
	case "open":
		result.Status = deckhandpb.ConversationStatus_CONVERSATION_STATUS_OPEN
	case "resolved":
		result.Status = deckhandpb.ConversationStatus_CONVERSATION_STATUS_RESOLVED
	case "pending", "snoozed":
		result.Status = deckhandpb.ConversationStatus_CONVERSATION_STATUS_PENDING
	default:
		result.Status = deckhandpb.ConversationStatus_CONVERSATION_STATUS_UNSPECIFIED
	}

	// Timestamps
	if conv.CreatedAt > 0 {
		result.CreatedAt = timestamppb.New(time.Unix(conv.CreatedAt, 0))
	}
	if conv.LastActivityAt > 0 {
		result.UpdatedAt = timestamppb.New(time.Unix(conv.LastActivityAt, 0))
	}

	// Last message. Every message moves the last activity in Chatwoot, so one the
	// customer may not learn of does not decide the update time either.
	if n := len(conv.Messages); n > 0 {
		if readable := s.customerMessages(conv.Messages); len(readable) > 0 {
			result.LastMessage = readable[len(readable)-1]
		}
		if !conv.Messages[n-1].ForCustomer() {
			result.UpdatedAt = result.CreatedAt
			if result.LastMessage != nil {
				setLastMessage(result, result.LastMessage)
			}
		}
	}

	// Subject stored in custom attributes
	if conv.CustomAttributes != nil {
		if subject, ok := conv.CustomAttributes["subject"]; ok {
			result.Subject = subject
		}
	}

	return result
}

// chatwootMsgToProto converts a Chatwoot message for a customer. It is the only
// place that builds a DeckhandMessage and returns nil for a message the customer
// may not learn of, so no method can send one.
func (s *Server) chatwootMsgToProto(msg *chatwoot.Message) *deckhandpb.DeckhandMessage {
	if !msg.ForCustomer() {
		return nil
	}
	result := &deckhandpb.DeckhandMessage{
		Id:             fmt.Sprintf("%d", msg.ID),
		ConversationId: fmt.Sprintf("%d", msg.ConversationID),
		Content:        msg.Content,
	}

	// The type says who wrote it. Chatwoot leaves the sender out of automatic
	// messages and names bots and agents in more ways than one.
	switch msg.MessageType {
	case chatwoot.MessageTypeIncoming:
		result.Sender = deckhandpb.MessageSender_MESSAGE_SENDER_USER
	case chatwoot.MessageTypeOutgoing:
		result.Sender = deckhandpb.MessageSender_MESSAGE_SENDER_AGENT
	default:
		result.Sender = deckhandpb.MessageSender_MESSAGE_SENDER_SYSTEM
	}

	// Timestamp
	if msg.CreatedAt > 0 {
		result.CreatedAt = timestamppb.New(time.Unix(msg.CreatedAt, 0))
	}

	return result
}

func (s *Server) lookupTenantIdentity(ctx context.Context, tenantID string) (string, string) {
	var name string
	var email string

	if s.quartermaster != nil {
		tenant, err := s.quartermaster.GetTenant(ctx, tenantID)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to fetch tenant info for contact enrichment")
		} else if tenant != nil && tenant.Tenant != nil {
			name = tenant.Tenant.Name
		}
	}

	if s.purser != nil {
		billing, err := s.purser.GetBillingStatus(ctx, tenantID)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to fetch billing info for contact enrichment")
		} else if billing != nil && billing.Subscription != nil {
			email = billing.Subscription.BillingEmail
		}
	}

	return name, email
}
