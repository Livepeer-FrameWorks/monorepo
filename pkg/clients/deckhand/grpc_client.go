package deckhand

import (
	"context"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const DefaultServerName = "deckhand.internal"

// GRPCClient is the gRPC client for Deckhand (Support Messaging)
type GRPCClient struct {
	conn    *grpc.ClientConn
	client  deckhandpb.DeckhandServiceClient
	logger  logging.Logger
	timeout time.Duration
}

// GRPCConfig represents the configuration for the gRPC client
type GRPCConfig struct {
	// GRPCAddr is the gRPC server address (host:port, no scheme)
	GRPCAddr string
	// Timeout for gRPC calls
	Timeout time.Duration
	// Logger for the client
	Logger logging.Logger
	// ServiceToken for service-to-service authentication
	ServiceToken  string
	AllowInsecure bool
	CACertFile    string
	ServerName    string
}

// authInterceptor propagates authentication to gRPC metadata.
func authInterceptor(serviceToken string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Delete("x-user-id")
		md.Delete("x-tenant-id")

		if userID := ctxkeys.GetUserID(ctx); userID != "" {
			md.Set("x-user-id", userID)
		}
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" {
			md.Set("x-tenant-id", tenantID)
		}

		// Use user's JWT from context if available, otherwise fall back to service token
		if jwtToken := ctxkeys.GetJWTToken(ctx); jwtToken != "" {
			md.Set("authorization", "Bearer "+jwtToken)
		} else if serviceToken != "" {
			md.Set("authorization", "Bearer "+serviceToken)
		}

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// NewGRPCClient creates a new gRPC client for Deckhand
func NewGRPCClient(config GRPCConfig) (*GRPCClient, error) {
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}

	tlsCfg := grpcutil.ClientTLSConfig{
		CACertFile:        config.CACertFile,
		ServerName:        config.ServerName,
		DefaultServerName: DefaultServerName,
		AllowInsecure:     config.AllowInsecure,
	}
	transport, err := grpcutil.ClientTLS(tlsCfg, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Deckhand gRPC TLS: %w", err)
	}

	conn, err := grpc.NewClient(
		config.GRPCAddr,
		transport,
		grpcutil.WithReconnectBackoff(),
		grpcutil.ReplicaClientKeepalive(),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithChainUnaryInterceptor(
			authInterceptor(config.ServiceToken),
			clients.FailsafeUnaryInterceptor("deckhand", config.Logger, clients.WithRPCTimeout(config.Timeout)),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Deckhand gRPC: %w", err)
	}

	return &GRPCClient{
		conn:    conn,
		client:  deckhandpb.NewDeckhandServiceClient(conn),
		logger:  config.Logger,
		timeout: config.Timeout,
	}, nil
}

// Close closes the gRPC connection
func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// ListConversations returns up to perPage conversations of a tenant, the most
// recently active first. after is the end cursor of the previous page, empty for
// the first.
func (c *GRPCClient) ListConversations(ctx context.Context, tenantID, after string, perPage int32) (*deckhandpb.ListConversationsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.ListConversations(ctx, &deckhandpb.ListConversationsRequest{
		TenantId: tenantID,
		After:    after,
		PerPage:  perPage,
	})
}

// SearchConversations searches conversations for a tenant by keyword.
func (c *GRPCClient) SearchConversations(ctx context.Context, tenantID, query string, page, perPage int32) (*deckhandpb.SearchConversationsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.SearchConversations(ctx, &deckhandpb.SearchConversationsRequest{
		TenantId: tenantID,
		Query:    query,
		Page:     page,
		PerPage:  perPage,
	})
}

// GetConversation returns a single conversation by ID
func (c *GRPCClient) GetConversation(ctx context.Context, conversationID string) (*deckhandpb.DeckhandConversation, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.GetConversation(ctx, &deckhandpb.GetConversationRequest{
		ConversationId: conversationID,
	})
}

// CreateConversation creates a new conversation
func (c *GRPCClient) CreateConversation(ctx context.Context, subject, initialMessage string, customAttrs map[string]string) (*deckhandpb.DeckhandConversation, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.CreateConversation(ctx, &deckhandpb.CreateConversationRequest{
		Subject:          subject,
		InitialMessage:   initialMessage,
		CustomAttributes: customAttrs,
	})
}

// ListMessages returns the newest perPage messages of a conversation, oldest
// first. With before, a message ID, they are the newest older than that message.
func (c *GRPCClient) ListMessages(ctx context.Context, conversationID, before string, perPage int32) (*deckhandpb.ListMessagesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.ListMessages(ctx, &deckhandpb.ListMessagesRequest{
		ConversationId: conversationID,
		Before:         before,
		PerPage:        perPage,
	})
}

// SendMessage sends a message in a conversation
func (c *GRPCClient) SendMessage(ctx context.Context, conversationID, content string) (*deckhandpb.DeckhandMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.client.SendMessage(ctx, &deckhandpb.SendMessageRequest{
		ConversationId: conversationID,
		Content:        content,
	})
}
