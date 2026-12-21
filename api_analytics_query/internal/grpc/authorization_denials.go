package grpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	authorizationDenialsDefaultLimit = 1000
	authorizationDenialsMaxLimit     = 5000
	// authorizationDenialsMaxWindow is the retention of authorization_denials.
	authorizationDenialsMaxWindow = 90 * 24 * time.Hour
	// authorizationDenialsSettle covers Bridge's flush interval and its retries.
	authorizationDenialsSettle = 5 * time.Minute
)

// authorizationDenialsCursor pins every page of one read to the window and the
// rows its first page saw. Times are Unix milliseconds.
type authorizationDenialsCursor struct {
	Since     int64  `json:"s"`
	Until     int64  `json:"u"`
	AsOf      int64  `json:"a"`
	Limit     int    `json:"l"`
	Page      int    `json:"p"`
	PageCount int    `json:"n"`
	Dropped   uint64 `json:"d"`
	Settling  bool   `json:"w"`
	AfterTime int64  `json:"t"`
	AfterID   string `json:"i"`
}

func (c authorizationDenialsCursor) encode() (string, error) {
	raw, err := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

func decodeAuthorizationDenialsCursor(encoded string) (authorizationDenialsCursor, bool) {
	var c authorizationDenialsCursor
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return c, false
	}
	id, err := uuid.Parse(c.AfterID)
	if err != nil {
		return c, false
	}
	c.AfterID = id.String()
	return c, c.Since < c.Until && c.Until-c.Since <= authorizationDenialsMaxWindow.Milliseconds() &&
		c.Limit > 0 && c.Limit <= authorizationDenialsMaxLimit && c.Page >= 1 && c.Page < c.PageCount
}

// ListAuthorizationDenials pages through the refused API operations of every
// tenant for platform operators, oldest first. A mirrored copy of a record
// shares its event_id and counts once.
func (s *PeriscopeServer) ListAuthorizationDenials(ctx context.Context, req *pb.ListAuthorizationDenialsRequest) (*pb.ListAuthorizationDenialsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	cursor, err := s.authorizationDenialsStart(ctx, req)
	if err != nil {
		return nil, err
	}

	resp := &pb.ListAuthorizationDenialsResponse{
		Since: timestamppb.New(time.UnixMilli(cursor.Since)), Until: timestamppb.New(time.UnixMilli(cursor.Until)),
		Page: int32(cursor.Page + 1), PageCount: int32(cursor.PageCount), Dropped: cursor.Dropped, Settling: cursor.Settling,
	}
	err = s.scanPlatformRows(ctx, "authorization denials", `
		SELECT toUnixTimestamp64Milli(timestamp) AS at, toString(event_id), toString(tenant_id), principal_type, principal_ref,
			action, result, target_class, target_ref
		FROM periscope.authorization_denials
		WHERE timestamp >= fromUnixTimestamp64Milli(toInt64(?)) AND timestamp < fromUnixTimestamp64Milli(toInt64(?))
			AND recorded_at <= fromUnixTimestamp64Milli(toInt64(?)) AND dropped_count = 0
			AND (timestamp, event_id) > (fromUnixTimestamp64Milli(toInt64(?)), toUUID(?))
		ORDER BY timestamp, event_id
		LIMIT 1 BY event_id
		LIMIT ?`, func(rows *periscopequerydb.Rows) error {
		d := &pb.PlatformAuthorizationDenial{}
		var at int64
		if scanErr := rows.Scan(&at, &d.EventId, &d.TenantId, &d.PrincipalType, &d.PrincipalRef, &d.Action, &d.Result, &d.TargetClass, &d.TargetRef); scanErr != nil {
			return scanErr
		}
		d.OccurredAt = timestamppb.New(time.UnixMilli(at))
		cursor.AfterTime, cursor.AfterID = at, d.EventId
		resp.Denials = append(resp.Denials, d)
		return nil
	}, cursor.Since, cursor.Until, cursor.AsOf, cursor.AfterTime, cursor.AfterID, cursor.Limit)
	if err != nil {
		return nil, err
	}
	if cursor.Page++; cursor.Page < cursor.PageCount {
		if len(resp.Denials) < cursor.Limit {
			return nil, status.Error(codes.Aborted, "records of the window expired during the read; start again without a cursor")
		}
		if resp.NextCursor, err = cursor.encode(); err != nil {
			return nil, status.Errorf(codes.Internal, "encode cursor: %v", err)
		}
	}
	return resp, nil
}

// authorizationDenialsStart returns the position a page starts after: the
// request's cursor, or the head of a new read whose size it counts.
func (s *PeriscopeServer) authorizationDenialsStart(ctx context.Context, req *pb.ListAuthorizationDenialsRequest) (authorizationDenialsCursor, error) {
	if req.GetCursor() != "" {
		cursor, ok := decodeAuthorizationDenialsCursor(req.GetCursor())
		if !ok {
			return cursor, status.Error(codes.InvalidArgument, "invalid cursor")
		}
		return cursor, nil
	}
	now := time.Now().UTC()
	until := now.Add(-authorizationDenialsSettle)
	if req.GetUntil() != nil {
		until = req.GetUntil().AsTime()
	}
	since := until.Add(-24 * time.Hour)
	if req.GetSince() != nil {
		since = req.GetSince().AsTime()
	}
	if until.UnixMilli() <= since.UnixMilli() || until.Sub(since) > authorizationDenialsMaxWindow {
		return authorizationDenialsCursor{}, status.Errorf(codes.InvalidArgument, "since must be before until and the window at most %s", authorizationDenialsMaxWindow)
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = authorizationDenialsDefaultLimit
	}
	cursor := authorizationDenialsCursor{
		Since: since.UnixMilli(), Until: until.UnixMilli(), AsOf: now.UnixMilli(), Limit: min(limit, authorizationDenialsMaxLimit),
		Settling: until.After(now.Add(-authorizationDenialsSettle)), AfterID: uuid.Nil.String(),
	}
	var total uint64
	err := s.scanPlatformRows(ctx, "authorization denial count", `
		SELECT toUInt64(countIf(n = 0)), toUInt64(sum(n))
		FROM (
			SELECT event_id, any(dropped_count) AS n
			FROM periscope.authorization_denials
			WHERE timestamp >= fromUnixTimestamp64Milli(toInt64(?)) AND timestamp < fromUnixTimestamp64Milli(toInt64(?))
				AND recorded_at <= fromUnixTimestamp64Milli(toInt64(?))
			GROUP BY event_id
		)`, func(rows *periscopequerydb.Rows) error {
		return rows.Scan(&total, &cursor.Dropped)
	}, cursor.Since, cursor.Until, cursor.AsOf)
	if err != nil {
		return cursor, err
	}
	pageSize := uint64(cursor.Limit)
	cursor.PageCount = int(max(1, (total+pageSize-1)/pageSize))
	return cursor, nil
}
