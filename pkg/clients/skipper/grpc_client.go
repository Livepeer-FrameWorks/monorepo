package skipper

import (
	"context"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	skipperpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const DefaultServerName = "skipper.internal"

// GRPCClient is the gRPC client for Skipper.
type GRPCClient struct {
	conn   *grpc.ClientConn
	client skipperpb.SkipperChatServiceClient
	logger logging.Logger
}

// GRPCConfig holds the configuration for the Skipper gRPC client.
type GRPCConfig struct {
	GRPCAddr      string
	Timeout       time.Duration
	Logger        logging.Logger
	ServiceToken  string
	AllowInsecure bool
	CACertFile    string
	ServerName    string
}

func authInterceptor(serviceToken string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = attachAuthMetadata(ctx, serviceToken)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func streamAuthInterceptor(serviceToken string) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		ctx = attachAuthMetadata(ctx, serviceToken)
		return streamer(ctx, desc, cc, method, opts...)
	}
}

func attachAuthMetadata(ctx context.Context, serviceToken string) context.Context {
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

	if jwtToken := ctxkeys.GetJWTToken(ctx); jwtToken != "" {
		md.Set("authorization", "Bearer "+jwtToken)
	} else if serviceToken != "" {
		md.Set("authorization", "Bearer "+serviceToken)
	}

	return metadata.NewOutgoingContext(ctx, md)
}

// NewGRPCClient creates a new gRPC client for Skipper.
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
		return nil, fmt.Errorf("configure Skipper gRPC TLS: %w", err)
	}

	conn, err := grpc.NewClient(
		config.GRPCAddr,
		transport,
		grpcutil.WithReconnectBackoff(),
		grpcutil.ReplicaClientKeepalive(),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithChainUnaryInterceptor(
			authInterceptor(config.ServiceToken),
			clients.FailsafeUnaryInterceptor("skipper", config.Logger, clients.WithRPCTimeout(config.Timeout)),
		),
		grpc.WithChainStreamInterceptor(
			streamAuthInterceptor(config.ServiceToken),
			clients.FailsafeStreamInterceptor("skipper", config.Logger),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Skipper gRPC: %w", err)
	}

	return &GRPCClient{
		conn:   conn,
		client: skipperpb.NewSkipperChatServiceClient(conn),
		logger: config.Logger,
	}, nil
}

// Close closes the gRPC connection.
func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// Chat opens a server-streaming Chat RPC. The caller iterates over the
// returned stream to receive SkipperChatEvent messages.
func (c *GRPCClient) Chat(ctx context.Context, req *skipperpb.SkipperChatRequest) (grpc.ServerStreamingClient[skipperpb.SkipperChatEvent], error) {
	return c.client.Chat(ctx, req)
}

// ListConversations lists conversations for the authenticated user.
func (c *GRPCClient) ListConversations(ctx context.Context, limit, offset int32) (*skipperpb.ListSkipperConversationsResponse, error) {
	return c.client.ListConversations(ctx, &skipperpb.ListSkipperConversationsRequest{
		Limit:  limit,
		Offset: offset,
	})
}

// GetConversation returns a single conversation with messages.
func (c *GRPCClient) GetConversation(ctx context.Context, id string) (*skipperpb.SkipperConversationDetail, error) {
	return c.client.GetConversation(ctx, &skipperpb.GetSkipperConversationRequest{
		Id: id,
	})
}

// DeleteConversation deletes a conversation.
func (c *GRPCClient) DeleteConversation(ctx context.Context, id string) (*skipperpb.DeleteSkipperConversationResponse, error) {
	return c.client.DeleteConversation(ctx, &skipperpb.DeleteSkipperConversationRequest{
		Id: id,
	})
}

// UpdateConversationTitle updates the title of a conversation.
func (c *GRPCClient) UpdateConversationTitle(ctx context.Context, id, title string) (*skipperpb.SkipperConversationSummary, error) {
	return c.client.UpdateConversationTitle(ctx, &skipperpb.UpdateSkipperConversationTitleRequest{
		Id:    id,
		Title: title,
	})
}

// ListReports lists investigation reports for the authenticated tenant.
func (c *GRPCClient) ListReports(ctx context.Context, limit, offset int32) (*skipperpb.ListSkipperReportsResponse, error) {
	return c.client.ListReports(ctx, &skipperpb.ListSkipperReportsRequest{
		Limit:  limit,
		Offset: offset,
	})
}

// GetReport returns a single investigation report.
func (c *GRPCClient) GetReport(ctx context.Context, id string) (*skipperpb.SkipperReport, error) {
	return c.client.GetReport(ctx, &skipperpb.GetSkipperReportRequest{Id: id})
}

// MarkReportsRead marks investigation reports as read.
func (c *GRPCClient) MarkReportsRead(ctx context.Context, ids []string) (*skipperpb.MarkSkipperReportsReadResponse, error) {
	return c.client.MarkReportsRead(ctx, &skipperpb.MarkSkipperReportsReadRequest{Ids: ids})
}

// GetUnreadReportCount returns the count of unread investigation reports.
func (c *GRPCClient) GetUnreadReportCount(ctx context.Context) (*skipperpb.GetUnreadReportCountResponse, error) {
	return c.client.GetUnreadReportCount(ctx, &skipperpb.GetUnreadReportCountRequest{})
}
