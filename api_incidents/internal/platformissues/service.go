package platformissues

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"frameworks/api_incidents/internal/database/lookoutdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Settings struct {
	DiscordURL   string
	MarketingURL string
}

type Service struct {
	pb.UnimplementedPlatformIssueServiceServer
	DB       *sql.DB
	TenantID string
	Settings func() Settings
}

func publishActor(ctx context.Context) (string, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return "", err
	}
	actor, err := uuid.Parse(ctxkeys.GetUserID(ctx))
	if err != nil || actor == uuid.Nil {
		return "", status.Error(codes.PermissionDenied, "valid platform operator identity required")
	}
	return actor.String(), nil
}

func (s *Service) ListPlatformIssues(ctx context.Context, req *pb.ListPlatformIssuesRequest) (*pb.PlatformIssues, error) {
	if _, err := publishActor(ctx); err != nil {
		return nil, err
	}
	var cursor sql.NullString
	if req.GetBeforeId() != "" {
		id, err := parseID(req.GetBeforeId(), "beforeId")
		if err != nil {
			return nil, err
		}
		cursor = sql.NullString{String: id, Valid: true}
	}
	q := lookoutdb.New(s.DB)
	rows, err := q.ListPlatformIssues(ctx, lookoutdb.ListPlatformIssuesParams{TenantID: s.TenantID, BeforeID: cursor})
	if err != nil {
		return nil, err
	}
	var response pb.PlatformIssues
	if len(rows) > 50 {
		rows = rows[:50]
		response.NextBeforeId = rows[49].ID
	}
	response.Issues, err = s.adminIssues(ctx, q, rows)
	return &response, err
}

func (s *Service) SavePlatformIssue(ctx context.Context, req *pb.SavePlatformIssueRequest) (*pb.PlatformIssue, error) {
	cfg := s.Settings()
	actor, err := publishActor(ctx)
	if err != nil {
		return nil, err
	}
	if err = validateSave(req); err != nil {
		return nil, err
	}
	var id string
	if req.GetId() == "" {
		if req.GetExpectedVersion() != 0 {
			return nil, status.Error(codes.InvalidArgument, "new issues require version zero")
		}
		newID, newErr := uuid.NewV7()
		if newErr != nil {
			return nil, newErr
		}
		id = newID.String()
	} else if id, err = parseID(req.GetId(), "id"); err != nil {
		return nil, err
	}
	content, err := protojson.Marshal(req.GetContent())
	if err != nil {
		return nil, err
	}
	action := "draft"
	if req.GetPublish() {
		action = "publish"
	}
	return s.mutate(ctx, actor, id, req.GetRequestId(), action, req, func(q *lookoutdb.Queries) (lookoutdb.LookoutPlatformIssue, error) {
		var issue lookoutdb.LookoutPlatformIssue
		var mutationErr error
		if req.GetId() != "" {
			issue, mutationErr = s.lockIssue(ctx, q, id, req.GetExpectedVersion())
			if mutationErr != nil {
				return issue, mutationErr
			}
			if issue.Withdrawn {
				return issue, status.Error(codes.FailedPrecondition, "withdrawn issues cannot be edited")
			}
		}
		if req.GetPublish() {
			if issue.PublishedRevision == 0 && req.GetContent().GetStatus() == "resolved" {
				return issue, status.Error(codes.FailedPrecondition, "open the issue before resolving it")
			}
			if issue.PublishedStatus == "resolved" && req.GetContent().GetStatus() != "resolved" {
				return issue, status.Error(codes.FailedPrecondition, "open a new issue for a recurrence")
			}
		}
		links := make([]string, 0, len(req.GetLinkedIncidentIds()))
		seen := make(map[string]bool)
		for _, raw := range req.GetLinkedIncidentIds() {
			link, parseErr := parseID(raw, "linked incident")
			if parseErr != nil {
				return issue, parseErr
			}
			if seen[link] {
				continue
			}
			seen[link] = true
			if !contains(issue.LinkedIncidentIds, link) {
				verified, verifyErr := q.IsVerifiedPlatformIssueEvidence(ctx, link)
				if verifyErr != nil {
					return issue, verifyErr
				}
				if !verified {
					return issue, status.Error(codes.InvalidArgument, "linked incident is not verified platform evidence")
				}
			}
			links = append(links, link)
		}
		if req.GetId() == "" {
			issue, mutationErr = q.CreatePlatformIssue(ctx, lookoutdb.CreatePlatformIssueParams{
				TenantID: s.TenantID, ID: id, PublicID: uuid.NewString(), Draft: content,
				LinkedIncidentIds: links, OwnerID: req.GetOwnerId(), InternalReference: req.GetInternalReference(),
			})
		} else {
			issue, mutationErr = q.UpdatePlatformIssue(ctx, lookoutdb.UpdatePlatformIssueParams{
				TenantID: s.TenantID, ID: id, Draft: content,
				LinkedIncidentIds: links, OwnerID: req.GetOwnerId(), InternalReference: req.GetInternalReference(),
			})
		}
		if mutationErr != nil || !req.GetPublish() {
			return issue, mutationErr
		}
		return s.publish(ctx, q, issue, req.GetContent().GetStatus(), content, cfg, req.GetAlreadyAnnounced(), false)
	})
}

func (s *Service) mutate(ctx context.Context, actor, id, requestID, action string, req proto.Message, apply func(*lookoutdb.Queries) (lookoutdb.LookoutPlatformIssue, error)) (*pb.PlatformIssue, error) {
	key, err := parseID(requestID, "requestId")
	if err != nil {
		return nil, err
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	var response *pb.PlatformIssue
	err = database.WithRetryablePostgresTx(ctx, s.DB, nil, func(tx *sql.Tx) error {
		q := lookoutdb.New(tx)
		inserted, reserveErr := q.ReservePlatformIssueOperation(ctx, lookoutdb.ReservePlatformIssueOperationParams{
			TenantID: s.TenantID, RequestID: key, IssueID: id, ActorID: actor, Action: action, Fingerprint: fingerprint,
		})
		if reserveErr != nil {
			return reserveErr
		}
		var issue lookoutdb.LookoutPlatformIssue
		var applyErr error
		if inserted == 0 {
			op, readErr := q.GetPlatformIssueOperation(ctx, lookoutdb.GetPlatformIssueOperationParams{TenantID: s.TenantID, RequestID: key})
			if readErr != nil {
				return readErr
			}
			if op.Fingerprint != fingerprint || op.ActorID != actor || op.Action != action {
				return status.Error(codes.AlreadyExists, "request ID was already used")
			}
			issue, applyErr = q.GetPlatformIssue(ctx, lookoutdb.GetPlatformIssueParams{TenantID: s.TenantID, ID: op.IssueID})
		} else {
			issue, applyErr = apply(q)
		}
		if applyErr != nil {
			return applyErr
		}
		issues, readErr := s.adminIssues(ctx, q, []lookoutdb.LookoutPlatformIssue{issue})
		if readErr == nil {
			response = issues[0]
		}
		return readErr
	})
	return response, err
}

func (s *Service) lockIssue(ctx context.Context, q *lookoutdb.Queries, id string, version int32) (lookoutdb.LookoutPlatformIssue, error) {
	issue, err := q.LockPlatformIssue(ctx, lookoutdb.LockPlatformIssueParams{TenantID: s.TenantID, ID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return issue, status.Error(codes.NotFound, "platform issue not found")
	}
	if err != nil {
		return issue, err
	}
	if issue.Version != version {
		return issue, status.Error(codes.Aborted, "platform issue changed, reload it before saving")
	}
	return issue, nil
}

func (s *Service) publish(ctx context.Context, q *lookoutdb.Queries, issue lookoutdb.LookoutPlatformIssue, lifecycle string, content []byte, cfg Settings, manual, withdrawal bool) (lookoutdb.LookoutPlatformIssue, error) {
	if manual || withdrawal {
		// A manual announcement or withdrawal supersedes older unsent messages.
		// Keep in-flight and uncertain creates available for reconciliation.
		if err := q.CancelUnsentPlatformIssueDeliveries(ctx, lookoutdb.CancelUnsentPlatformIssueDeliveriesParams{
			TenantID: s.TenantID, IssueID: issue.ID,
		}); err != nil {
			return issue, err
		}
	}
	issue, err := q.SetPlatformIssuePublication(ctx, lookoutdb.SetPlatformIssuePublicationParams{
		TenantID: s.TenantID, ID: issue.ID, PublishedStatus: lifecycle, Withdrawn: withdrawal,
	})
	if err != nil {
		return issue, err
	}
	target, _ := webhookTarget(cfg.DiscordURL)
	state := "queued"
	switch {
	case manual:
		state = "manual"
	case target == "":
		state = "disabled"
	}
	err = q.CreatePlatformIssueUpdate(ctx, lookoutdb.CreatePlatformIssueUpdateParams{
		TenantID: s.TenantID, IssueID: issue.ID, Revision: issue.PublishedRevision, Content: content,
		PublishedAt: issue.PublishedAt.Time, Withdrawal: withdrawal, WebhookID: target, DeliveryState: state,
	})
	return issue, err
}

func (s *Service) adminIssues(ctx context.Context, q *lookoutdb.Queries, rows []lookoutdb.LookoutPlatformIssue) ([]*pb.PlatformIssue, error) {
	issues := make([]*pb.PlatformIssue, 0, len(rows))
	if len(rows) == 0 {
		return issues, nil
	}
	ids := make([]string, 0, len(rows))
	byID := make(map[string]*pb.PlatformIssue, len(rows))
	for _, row := range rows {
		var draft pb.PlatformIssueContent
		if err := protojson.Unmarshal(row.Draft, &draft); err != nil {
			return nil, err
		}
		issue := &pb.PlatformIssue{
			Id: row.ID, PublicId: row.PublicID, Version: row.Version, Draft: &draft,
			PublishedRevision: row.PublishedRevision, PublishedStatus: row.PublishedStatus, Withdrawn: row.Withdrawn,
			OwnerId: row.OwnerID, InternalReference: row.InternalReference, LinkedIncidentIds: row.LinkedIncidentIds,
		}
		ids = append(ids, row.ID)
		issues = append(issues, issue)
		byID[row.ID] = issue
	}
	deliveries, err := q.ListPlatformIssueDeliveries(ctx, lookoutdb.ListPlatformIssueDeliveriesParams{TenantID: s.TenantID, IssueIds: ids})
	if err != nil {
		return nil, err
	}
	for _, row := range deliveries {
		issue := byID[row.IssueID]
		issue.Deliveries = append(issue.Deliveries, &pb.PlatformIssueDelivery{Revision: row.Revision, State: row.DeliveryState, LastError: row.LastError})
	}
	return issues, nil
}

func (s *Service) ReadPublishedPlatformIssues(ctx context.Context, _ *pb.ReadPublishedPlatformIssuesRequest) (*pb.PublishedPlatformIssues, error) {
	if !middleware.IsServiceCall(ctx) || ctxkeys.GetTenantID(ctx) != "" {
		return nil, status.Error(codes.PermissionDenied, "status feed requires a platform service call")
	}
	checked := time.Now()
	rows, err := lookoutdb.New(s.DB).ListPublishedPlatformIssueUpdates(ctx, s.TenantID)
	if err != nil {
		return nil, err
	}
	issues := make([]*pb.PublishedPlatformIssue, 0)
	byID := make(map[string]*pb.PublishedPlatformIssue)
	for _, row := range rows {
		var content pb.PlatformIssueContent
		if err = protojson.Unmarshal(row.Content, &content); err != nil {
			return nil, err
		}
		when := timestamppb.New(row.PublishedAt)
		issue := byID[row.PublicID]
		if issue == nil {
			issue = &pb.PublishedPlatformIssue{PublicId: row.PublicID, PublishedAt: when}
			issues = append(issues, issue)
			byID[row.PublicID] = issue
		}
		issue.Kind = content.GetKind()
		issue.Status = content.GetStatus()
		issue.Title = content.GetTitle()
		issue.ImpactSummary = content.GetImpactSummary()
		issue.Workaround = content.GetWorkaround()
		issue.Scope = content.GetScope()
		issue.AffectedFrom = content.GetAffectedFrom()
		issue.AffectedTo = content.GetAffectedTo()
		issue.NextUpdateAt = content.GetNextUpdateAt()
		issue.UpdatedAt = when
		issue.Updates = append(issue.Updates, &pb.PublishedPlatformIssueUpdate{
			Status: content.GetStatus(), Message: content.GetMessage(), PublishedAt: when,
		})
	}
	response := &pb.PublishedPlatformIssues{CheckedAt: timestamppb.New(checked)}
	for _, issue := range issues {
		if issue.GetStatus() == "resolved" {
			response.Recent = append(response.Recent, issue)
		} else {
			response.Open = append(response.Open, issue)
		}
	}
	return response, nil
}

func parseID(raw, name string) (string, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return "", status.Errorf(codes.InvalidArgument, "%s must be a UUID", name)
	}
	return id.String(), nil
}
