package grpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"frameworks/api_analytics_query/internal/database/periscopequerydb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	accountActivityDefaultLimit = 200
	accountActivityMaxLimit     = 1000
	// accountActivityMaxWindow is the shortest retention of the tables read.
	accountActivityMaxWindow = 90 * 24 * time.Hour
	// accountActivitySettle covers the producers' flush intervals and retries.
	accountActivitySettle = 5 * time.Minute

	activityOK      = "ok"
	activityRefused = "refused"
)

type activityKind struct{ category, action, result string }

// activityKinds translates what is stored to the feed's names. A service event
// and the domain event of the same fact have the same translation. A type that
// is not listed is not part of the feed.
var activityKinds = map[string]activityKind{
	"tenant_created":  {"signup", "account.created", activityOK},
	"tenant.created":  {"signup", "account.created", activityOK},
	"auth_registered": {"signup", "account.registered", activityOK},
	"signup_refused":  {"signup", "signup.refused", activityRefused},

	"auth_login_succeeded":  {"sign_in", "sign_in", activityOK},
	"auth_login_failed":     {"sign_in", "sign_in", activityRefused},
	"user.sessions_revoked": {"sign_in", "sessions.revoked", activityOK},
	"auth_session.revoked":  {"sign_in", "session.revoked", activityOK},

	"operation_refused": {"refusal", "operation.refused", activityRefused},
	"api_refused":       {"refusal", "credential.refused", activityRefused},
	"publish_refused":   {"refusal", "publish.refused", activityRefused},

	"cluster_created":                {"cluster", "cluster.created", activityOK},
	"cluster_updated":                {"cluster", "cluster.updated", activityOK},
	"cluster_invite_created":         {"cluster", "cluster.invite_created", activityOK},
	"cluster.invite_created":         {"cluster", "cluster.invite_created", activityOK},
	"cluster_invite_revoked":         {"cluster", "cluster.invite_revoked", activityOK},
	"cluster.invite_revoked":         {"cluster", "cluster.invite_revoked", activityOK},
	"cluster_subscription_requested": {"cluster", "cluster.subscription_requested", activityOK},
	"cluster.subscription_requested": {"cluster", "cluster.subscription_requested", activityOK},
	"cluster_subscription_approved":  {"cluster", "cluster.subscription_approved", activityOK},
	"cluster.subscription_approved":  {"cluster", "cluster.subscription_approved", activityOK},
	"cluster_subscription_rejected":  {"cluster", "cluster.subscription_rejected", activityRefused},
	"cluster.subscription_rejected":  {"cluster", "cluster.subscription_rejected", activityRefused},

	"enrollment_token_created": {"enrollment", "enrollment_token.created", activityOK},
	"node_enrolled":            {"enrollment", "node.enrolled", activityOK},

	"push_targets_changed": {"target", "push_target.changed", activityOK},
	"pull_source_changed":  {"target", "pull_source.changed", activityOK},

	"webhook.endpoint_auto_disabled": {"webhook", "webhook.auto_disabled", activityOK},

	"token_created":     {"token", "api_token.created", activityOK},
	"api_token.created": {"token", "api_token.created", activityOK},
	"token_revoked":     {"token", "api_token.revoked", activityOK},
	"api_token.revoked": {"token", "api_token.revoked", activityOK},

	"stream_created":     {"stream", "stream.created", activityOK},
	"stream.created":     {"stream", "stream.created", activityOK},
	"stream_updated":     {"stream", "stream.updated", activityOK},
	"stream.updated":     {"stream", "stream.updated", activityOK},
	"stream_deleted":     {"stream", "stream.deleted", activityOK},
	"stream.deleted":     {"stream", "stream.deleted", activityOK},
	"stream.key_rotated": {"stream", "stream.key_rotated", activityOK},

	"wallet_linked":              {"account", "wallet.linked", activityOK},
	"wallet_unlinked":            {"account", "wallet.unlinked", activityOK},
	"account.suspended":          {"account", "account.suspended", activityOK},
	"user.active_changed":        {"account", "user.active_changed", activityOK},
	"user.tenant_account_closed": {"account", "account.closed", activityOK},
	"tenant_deleted":             {"account", "account.deleted", activityOK},
	"tenant.deleted":             {"account", "account.deleted", activityOK},
}

// activityNotRecorded names what the feed cannot show.
var activityNotRecorded = []string{
	"webhook endpoints that are created, changed or deleted (only an automatic disabling is recorded)",
	"which push target of a stream changed, and whether it was added, edited or removed",
	"a pull source given when a stream is created (shown as stream.created)",
	"refused machine enrollments, and tokens for machines without an account",
	"operator changes such as blocks, suspensions and pauses (see the audit of the command and Lookout)",
}

// accountActivityQuery merges the four tables that record account activity.
// Of an event's stored details it reads the coarse network, the credential
// type and the names of changed fields only.
const accountActivityQuery = `
	SELECT at, key, tenant, kind, network, actor, user, rtype, rid, detail, n
	FROM (
		SELECT min(toUnixTimestamp64Milli(e_time)) AS at, e_key AS key, e_tenant AS tenant, argMin(e_kind, e_legacy) AS kind,
			max(e_network) AS network, max(e_actor) AS actor, max(e_user) AS user, argMin(e_rtype, e_legacy) AS rtype,
			argMin(e_rid, e_legacy) AS rid, max(e_detail) AS detail, toUInt32(1) AS n
		FROM (
			SELECT timestamp AS e_time, toString(tenant_id) AS e_tenant, position(event_type, '.') = 0 AS e_legacy,
				if(event_id = toUUID('00000000-0000-0000-0000-000000000000'), toString(ingest_id), toString(event_id)) AS e_key,
				JSONExtract(details, 'changed_fields', 'Array(String)') AS e_fields,
				multiIf(event_type NOT IN ('stream_updated', 'stream.updated'), toString(event_type),
					has(e_fields, 'push_targets'), 'push_targets_changed',
					has(e_fields, 'pull_source'), 'pull_source_changed',
					toString(event_type)) AS e_kind,
				JSONExtractString(details, 'ip_bucket') AS e_network, toString(actor_auth_type) AS e_actor,
				ifNull(toString(user_id), '') AS e_user, toString(resource_type) AS e_rtype, ifNull(resource_id, '') AS e_rid,
				if(notEmpty(e_fields), arrayStringConcat(e_fields, ','), JSONExtractString(details, 'auth_type')) AS e_detail
			FROM periscope.api_events
			WHERE timestamp >= fromUnixTimestamp64Milli(toInt64(?)) AND timestamp < fromUnixTimestamp64Milli(toInt64(?))
				AND has(splitByChar(',', ?), toString(event_type))
		)
		GROUP BY e_key, e_tenant
		UNION ALL
		SELECT toUnixTimestamp64Milli(timestamp), toString(event_id), toString(tenant_id), 'operation_refused',
			'', toString(principal_type), '', '', '', concat(toString(action), ' ', toString(result), ' ', toString(target_class)), toUInt32(1)
		FROM periscope.authorization_denials
		WHERE timestamp >= fromUnixTimestamp64Milli(toInt64(?)) AND timestamp < fromUnixTimestamp64Milli(toInt64(?)) AND dropped_count = 0
		UNION ALL
		SELECT toInt64(toUnixTimestamp(timestamp)) * 1000, source_event_id, '',
			if(startsWith(toString(surface), 'signup/'), 'signup_refused', 'api_refused'),
			ip_prefix, '', '', '', '', concat(toString(surface), ' ', toString(reason)), failure_count
		FROM periscope.api_auth_failures
		WHERE timestamp >= fromUnixTimestamp64Milli(toInt64(?)) AND timestamp < fromUnixTimestamp64Milli(toInt64(?))
		UNION ALL
		SELECT toInt64(toUnixTimestamp(timestamp)) * 1000, source_event_id, ifNull(toString(tenant_id), ''), 'publish_refused',
			ip_prefix, '', '', '', '', concat(toString(protocol), ' ', toString(reason)), refusal_count
		FROM periscope.ingest_refusals
		WHERE timestamp >= fromUnixTimestamp64Milli(toInt64(?)) AND timestamp < fromUnixTimestamp64Milli(toInt64(?))
	)
	WHERE has(splitByChar(',', ?), kind) AND (? = '' OR tenant = ?) AND (at, key, tenant) > (toInt64(?), ?, ?)
	ORDER BY at, key, tenant
	LIMIT 1 BY key, tenant
	LIMIT ?`

// accountActivityCursor pins every page of one read to its window and filters.
// Times are Unix milliseconds.
type accountActivityCursor struct {
	Since       int64  `json:"s"`
	Until       int64  `json:"u"`
	Limit       int    `json:"l"`
	Tenant      string `json:"o,omitempty"`
	Action      string `json:"c,omitempty"`
	Result      string `json:"r,omitempty"`
	AfterTime   int64  `json:"t"`
	AfterKey    string `json:"k"`
	AfterTenant string `json:"n"`
}

func (c accountActivityCursor) valid() error {
	if c.Since >= c.Until || c.Until-c.Since > accountActivityMaxWindow.Milliseconds() {
		return status.Errorf(codes.InvalidArgument, "since must be before until and the window at most %s", accountActivityMaxWindow)
	}
	if c.Limit < 1 || c.Limit > accountActivityMaxLimit {
		return status.Errorf(codes.InvalidArgument, "limit must be at most %d", accountActivityMaxLimit)
	}
	if c.Tenant != "" {
		if !globalid.IsUUID(c.Tenant) {
			return status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
		}
	}
	if _, ok := activityKindsFor(c.Action, c.Result); !ok {
		return status.Errorf(codes.InvalidArgument, "no activity matches this action and result; results are ok and refused, actions are %s", strings.Join(activityNames(), ", "))
	}
	return nil
}

// activityKindsFor lists the stored kinds an action (or category) and a result
// select; an empty filter selects all.
func activityKindsFor(action, result string) ([]string, bool) {
	var kinds []string
	for name, kind := range activityKinds {
		if (action == "" || action == kind.category || action == kind.action) && (result == "" || result == kind.result) {
			kinds = append(kinds, name)
		}
	}
	slices.Sort(kinds)
	return kinds, len(kinds) > 0
}

func activityNames() []string {
	var names []string
	for _, kind := range activityKinds {
		names = append(names, kind.category, kind.action)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// ListAccountActivity pages through the recorded activity of every account,
// oldest first.
func (s *PeriscopeServer) ListAccountActivity(ctx context.Context, req *pb.ListAccountActivityRequest) (*pb.ListAccountActivityResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	cursor, err := accountActivityStart(req, now)
	if err != nil {
		return nil, err
	}
	if err = cursor.valid(); err != nil {
		return nil, err
	}
	resp := &pb.ListAccountActivityResponse{
		Since: timestamppb.New(time.UnixMilli(cursor.Since)), Until: timestamppb.New(time.UnixMilli(cursor.Until)),
		Settling: cursor.Until > now.Add(-accountActivitySettle).UnixMilli(), NotRecorded: activityNotRecorded,
	}
	selected, _ := activityKindsFor(cursor.Action, cursor.Result)
	stored := slices.Clone(selected)
	if slices.Contains(stored, "push_targets_changed") || slices.Contains(stored, "pull_source_changed") {
		stored = append(stored, "stream_updated", "stream.updated")
	}
	more := false
	err = s.scanPlatformRows(ctx, "account activity", accountActivityQuery, func(rows *periscopequerydb.Rows) error {
		event := &pb.AccountActivity{}
		var at int64
		var kindName string
		if scanErr := rows.Scan(&at, &event.EventId, &event.TenantId, &kindName, &event.Network, &event.ActorType, &event.UserId,
			&event.ResourceType, &event.ResourceId, &event.Detail, &event.Count); scanErr != nil {
			return scanErr
		}
		if len(resp.Events) == cursor.Limit {
			more = true
			return nil
		}
		kind := activityKinds[kindName]
		event.OccurredAt, event.Category, event.Action, event.Result = timestamppb.New(time.UnixMilli(at)), kind.category, kind.action, kind.result
		cursor.AfterTime, cursor.AfterKey, cursor.AfterTenant = at, event.EventId, event.TenantId
		resp.Events = append(resp.Events, event)
		return nil
	}, cursor.Since, cursor.Until, strings.Join(stored, ","), cursor.Since, cursor.Until, cursor.Since, cursor.Until, cursor.Since, cursor.Until,
		strings.Join(selected, ","), cursor.Tenant, cursor.Tenant, cursor.AfterTime, cursor.AfterKey, cursor.AfterTenant, cursor.Limit+1)
	if err != nil {
		return nil, err
	}
	if more {
		raw, encodeErr := json.Marshal(cursor)
		if encodeErr != nil {
			return nil, status.Errorf(codes.Internal, "encode cursor: %v", encodeErr)
		}
		resp.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return resp, nil
}

// accountActivityStart is the position a page starts after: the request's
// cursor, or the head of a new read.
func accountActivityStart(req *pb.ListAccountActivityRequest, now time.Time) (accountActivityCursor, error) {
	var cursor accountActivityCursor
	if req.GetCursor() != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.GetCursor())
		if err != nil || json.Unmarshal(raw, &cursor) != nil {
			return cursor, status.Error(codes.InvalidArgument, "invalid cursor")
		}
		return cursor, nil
	}
	until := now.Add(-accountActivitySettle)
	if req.GetUntil() != nil {
		until = req.GetUntil().AsTime()
	}
	since := until.Add(-24 * time.Hour)
	if req.GetSince() != nil {
		since = req.GetSince().AsTime()
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = accountActivityDefaultLimit
	}
	return accountActivityCursor{
		Since: since.UnixMilli(), Until: until.UnixMilli(), Limit: min(limit, accountActivityMaxLimit),
		Tenant: strings.ToLower(strings.TrimSpace(req.GetTenantId())), Action: strings.TrimSpace(req.GetAction()), Result: strings.TrimSpace(req.GetResult()),
	}, nil
}
