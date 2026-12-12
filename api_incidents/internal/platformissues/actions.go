package platformissues

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"frameworks/api_incidents/internal/database/lookoutdb"

	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Service) ActOnPlatformIssue(ctx context.Context, req *pb.ActOnPlatformIssueRequest) (*pb.PlatformIssue, error) {
	cfg := s.Settings()
	actor, err := publishActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.GetId(), "id")
	if err != nil {
		return nil, err
	}
	return s.mutate(ctx, actor, id, req.GetRequestId(), req.GetAction(), req, func(q *lookoutdb.Queries) (lookoutdb.LookoutPlatformIssue, error) {
		issue, lockErr := s.lockIssue(ctx, q, id, req.GetExpectedVersion())
		if lockErr != nil {
			return issue, lockErr
		}
		if req.GetAction() == "withdraw" {
			if issue.Withdrawn || issue.PublishedRevision == 0 {
				return issue, status.Error(codes.FailedPrecondition, "only a published issue can be withdrawn")
			}
			issue, lockErr = q.BumpPlatformIssueVersion(ctx, lookoutdb.BumpPlatformIssueVersionParams{TenantID: s.TenantID, ID: id})
			if lockErr != nil {
				return issue, lockErr
			}
			return s.publish(ctx, q, issue, "resolved", []byte(`{}`), cfg, false, true)
		}

		delivery, lockErr := q.LockPlatformIssueDelivery(ctx, lookoutdb.LockPlatformIssueDeliveryParams{
			TenantID: s.TenantID, IssueID: id, Revision: req.GetRevision(),
		})
		if errors.Is(lockErr, sql.ErrNoRows) {
			return issue, status.Error(codes.NotFound, "Discord delivery not found")
		}
		if lockErr != nil {
			return issue, lockErr
		}
		state, messageID, webhookID, reconcileErr := reconcileDelivery(req, delivery, issue.Withdrawn, cfg)
		if reconcileErr != nil {
			return issue, reconcileErr
		}
		if reconcileErr = q.ReconcilePlatformIssueDelivery(ctx, lookoutdb.ReconcilePlatformIssueDeliveryParams{
			TenantID: s.TenantID, IssueID: id, Revision: req.GetRevision(),
			DeliveryState: state, DiscordMessageID: messageID, WebhookID: webhookID,
		}); reconcileErr != nil {
			return issue, reconcileErr
		}
		return q.BumpPlatformIssueVersion(ctx, lookoutdb.BumpPlatformIssueVersionParams{TenantID: s.TenantID, ID: id})
	})
}

func reconcileDelivery(req *pb.ActOnPlatformIssueRequest, delivery lookoutdb.LookoutPlatformIssueUpdate, withdrawn bool, cfg Settings) (state, messageID, webhookID string, err error) {
	state, messageID, webhookID = delivery.DeliveryState, delivery.DiscordMessageID, delivery.WebhookID
	switch req.GetAction() {
	case "retry":
		if state != "failed" || (withdrawn && !delivery.Withdrawal) {
			err = status.Error(codes.FailedPrecondition, "this Discord delivery cannot be retried")
			return
		}
		target, _ := webhookTarget(cfg.DiscordURL)
		if target == "" || target != webhookID {
			err = status.Error(codes.FailedPrecondition, "restore the original Discord webhook before retrying")
			return
		}
		state = "queued"
	case "confirm_absent":
		if state != "uncertain" {
			err = status.Error(codes.FailedPrecondition, "only an uncertain send can be confirmed absent")
			return
		}
		state = "queued"
		if withdrawn && !delivery.Withdrawal {
			state = "disabled"
		}
	case "adopt":
		if state != "uncertain" || !discordID(req.GetDiscordMessageId()) {
			err = status.Error(codes.InvalidArgument, "adoption requires an uncertain send and a Discord message ID")
			return
		}
		state, messageID = "published", req.GetDiscordMessageId()
	case "already_announced":
		if !contains([]string{"failed", "uncertain", "disabled"}, state) {
			err = status.Error(codes.FailedPrecondition, "this delivery cannot be marked manually announced")
			return
		}
		state, messageID = "manual", ""
	default:
		err = status.Error(codes.InvalidArgument, "unknown platform issue action")
	}
	return
}

func discordID(value string) bool {
	return len(value) >= 16 && len(value) <= 22 && strings.Trim(value, "0123456789") == ""
}
