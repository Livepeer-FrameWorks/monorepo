package resolvers

import (
	"context"
	"strings"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/demo"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// pushTargetError answers with the reason Commodore wrote for the caller, such
// as why it refuses a destination. The presenter alone would name only the
// kind of refusal. A platform fault still shows no more than its kind.
func pushTargetError(operation string, err error) error {
	return gatewayerrors.WithPublicMessage(operation+": "+gatewayerrors.PublicMessage(err), err)
}

// DoGetStreamPushTargets returns push targets for a stream (Stream.pushTargets field resolver).
func (r *Resolver) DoGetStreamPushTargets(ctx context.Context, streamID string) ([]*commodorepb.PushTarget, error) {
	if middleware.IsDemoMode(ctx) {
		return demo.GeneratePushTargets(streamID), nil
	}

	resp, err := r.Clients.Commodore.ListPushTargets(ctx, streamID)
	if err != nil {
		return nil, pushTargetError("failed to list push targets", err)
	}

	return resp.GetPushTargets(), nil
}

// DoCreatePushTarget creates a new multistream push target.
func (r *Resolver) DoCreatePushTarget(ctx context.Context, streamID string, input model.CreatePushTargetInput) (*commodorepb.PushTarget, error) {
	if err := middleware.RequirePermission(ctx, "streams:write"); err != nil {
		return nil, err
	}

	if middleware.IsDemoMode(ctx) {
		now := timestamppb.New(time.Now())
		platform := "custom"
		if input.Platform != nil && strings.TrimSpace(*input.Platform) != "" {
			platform = *input.Platform
		}
		videoChoice := "AUTO"
		if input.VideoChoice != nil {
			videoChoice = *input.VideoChoice
		}
		return &commodorepb.PushTarget{
			Id:          "push_target_demo_created",
			StreamId:    streamID,
			Platform:    platform,
			Name:        input.Name,
			VideoChoice: videoChoice,
			TargetUri:   restream.MaskTargetURI(input.TargetURI),
			IsEnabled:   true,
			Status:      "idle",
			CreatedAt:   now,
			UpdatedAt:   now,
		}, nil
	}

	req := &commodorepb.CreatePushTargetRequest{
		StreamId:  streamID,
		Name:      input.Name,
		TargetUri: input.TargetURI,
	}
	if input.VideoChoice != nil {
		req.VideoChoice = *input.VideoChoice
	}
	if input.Platform != nil {
		req.Platform = *input.Platform
	}

	target, err := r.Clients.Commodore.CreatePushTarget(ctx, req)
	if err != nil {
		return nil, pushTargetError("failed to create push target", err)
	}

	return target, nil
}

// DoUpdatePushTarget updates a multistream push target.
func (r *Resolver) DoUpdatePushTarget(ctx context.Context, id string, input model.UpdatePushTargetInput) (*commodorepb.PushTarget, error) {
	if err := middleware.RequirePermission(ctx, "streams:write"); err != nil {
		return nil, err
	}

	if middleware.IsDemoMode(ctx) {
		now := timestamppb.New(time.Now())
		name := "Backup CDN"
		if input.Name != nil && strings.TrimSpace(*input.Name) != "" {
			name = *input.Name
		}
		targetURI := "rtmp://rtmp.example.test/live/stream-key"
		if input.TargetURI != nil && strings.TrimSpace(*input.TargetURI) != "" {
			targetURI = *input.TargetURI
		}
		enabled := true
		if input.IsEnabled != nil {
			enabled = *input.IsEnabled
		}
		videoChoice := "AUTO"
		if input.VideoChoice != nil {
			videoChoice = *input.VideoChoice
		}
		return &commodorepb.PushTarget{
			Id:          id,
			StreamId:    demo.DemoStreamID,
			Platform:    "custom",
			Name:        name,
			VideoChoice: videoChoice,
			TargetUri:   restream.MaskTargetURI(targetURI),
			IsEnabled:   enabled,
			Status:      "idle",
			CreatedAt:   now,
			UpdatedAt:   now,
		}, nil
	}

	rawID, err := globalid.DecodeExpected(id, globalid.TypePushTarget)
	if err != nil {
		return nil, middleware.InvalidInput("invalid push target ID: %v", err)
	}

	req := &commodorepb.UpdatePushTargetRequest{
		Id: rawID,
	}

	if input.Name != nil {
		req.Name = input.Name
	}
	if input.TargetURI != nil {
		req.TargetUri = input.TargetURI
	}
	if input.IsEnabled != nil {
		req.IsEnabled = input.IsEnabled
	}
	if input.VideoChoice != nil {
		req.VideoChoice = input.VideoChoice
	}

	target, err := r.Clients.Commodore.UpdatePushTarget(ctx, req)
	if err != nil {
		return nil, pushTargetError("failed to update push target", err)
	}

	return target, nil
}

// DoDeletePushTarget deletes a multistream push target.
func (r *Resolver) DoDeletePushTarget(ctx context.Context, id string) (*model.DeleteSuccess, error) {
	if err := middleware.RequirePermission(ctx, "streams:write"); err != nil {
		return nil, err
	}

	if middleware.IsDemoMode(ctx) {
		return &model.DeleteSuccess{Success: true, DeletedID: id}, nil
	}

	rawID, err := globalid.DecodeExpected(id, globalid.TypePushTarget)
	if err != nil {
		return nil, middleware.InvalidInput("invalid push target ID: %v", err)
	}

	_, err = r.Clients.Commodore.DeletePushTarget(ctx, rawID)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil, middleware.NotFound("push target not found")
		}
		return nil, pushTargetError("failed to delete push target", err)
	}

	return &model.DeleteSuccess{Success: true, DeletedID: id}, nil
}
