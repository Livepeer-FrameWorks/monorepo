package lookout

import (
	"context"

	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"
)

type PlatformIssueClient interface {
	ListPlatformIssues(context.Context, *pb.ListPlatformIssuesRequest) (*pb.PlatformIssues, error)
	SavePlatformIssue(context.Context, *pb.SavePlatformIssueRequest) (*pb.PlatformIssue, error)
	ActOnPlatformIssue(context.Context, *pb.ActOnPlatformIssueRequest) (*pb.PlatformIssue, error)
	ReadPublishedPlatformIssues(context.Context, *pb.ReadPublishedPlatformIssuesRequest) (*pb.PublishedPlatformIssues, error)
}

var _ PlatformIssueClient = (*GRPCClient)(nil)

func (c *GRPCClient) ListPlatformIssues(ctx context.Context, req *pb.ListPlatformIssuesRequest) (*pb.PlatformIssues, error) {
	ctx, cancel := c.callCtx(ctx)
	defer cancel()
	return c.issues.ListPlatformIssues(ctx, req)
}

func (c *GRPCClient) SavePlatformIssue(ctx context.Context, req *pb.SavePlatformIssueRequest) (*pb.PlatformIssue, error) {
	ctx, cancel := c.callCtx(ctx)
	defer cancel()
	return c.issues.SavePlatformIssue(ctx, req)
}

func (c *GRPCClient) ActOnPlatformIssue(ctx context.Context, req *pb.ActOnPlatformIssueRequest) (*pb.PlatformIssue, error) {
	ctx, cancel := c.callCtx(ctx)
	defer cancel()
	return c.issues.ActOnPlatformIssue(ctx, req)
}

func (c *GRPCClient) ReadPublishedPlatformIssues(ctx context.Context, req *pb.ReadPublishedPlatformIssuesRequest) (*pb.PublishedPlatformIssues, error) {
	ctx, cancel := c.callCtx(ctx)
	defer cancel()
	return c.issues.ReadPublishedPlatformIssues(ctx, req)
}
