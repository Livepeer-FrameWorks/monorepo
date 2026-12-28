package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// blocklistRow is the shape every blocklist entry read returns.
type blocklistRow = commodoredb.InsertBlocklistEntryRow

// Enforcement points named in commodore_blocklist_refusals_total.
const (
	blocklistPointSignup            = "signup"
	blocklistPointSignupNetworkList = "signup_network_list"
	blocklistPointWallet            = "wallet"
	blocklistPointPushTarget        = "push_target"
	blocklistPointPullSource        = "pull_source"
	blocklistPointVideoImport       = "video_import"
	blocklistPointPlaybackWebhook   = "playback_webhook"
)

func blocklistEntryProto(row blocklistRow) *commodorepb.BlocklistEntry {
	entry := &commodorepb.BlocklistEntry{
		Id: row.ID, EntryType: row.EntryType, Value: row.Value, Reason: row.Reason,
		CreatedBy: row.CreatedBy, CreatedAt: timestamppb.New(row.CreatedAt), Cause: row.Cause,
	}
	if row.ExpiresAt.Valid {
		entry.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
	}
	if row.SourceTenantID.Valid {
		entry.SourceTenantId = row.SourceTenantID.String
	}
	return entry
}

// blocklistAdd is one entry to add.
type blocklistAdd struct {
	entryType    blocklist.Type
	value        string // canonical form, from blocklist.Normalize
	reason       string
	actor        string
	expiresAt    sql.NullTime
	sourceTenant sql.NullString
	// closure is set for a block that closing an account places. Every other
	// block is an operator's decision about abuse.
	closure bool
}

// Values of the column cause.
const (
	blockedForAbuse   = "abuse"
	blockedForClosure = "closure"
)

// addBlocklistEntryTx inserts the entry and audits it. An existing entry has
// its reason and expiry replaced when replace is set and is otherwise left
// unchanged and unaudited.
func addBlocklistEntryTx(ctx context.Context, q *commodoredb.Queries, add blocklistAdd, replace bool) (blocklistRow, bool, error) {
	cause := blockedForAbuse
	if add.closure {
		cause = blockedForClosure
	}
	row, err := q.InsertBlocklistEntry(ctx, commodoredb.InsertBlocklistEntryParams{
		EntryType: string(add.entryType), Value: add.value, Reason: add.reason, CreatedBy: add.actor,
		ExpiresAt: add.expiresAt, SourceTenantID: add.sourceTenant, Cause: cause,
	})
	created := err == nil
	action := "added"
	switch {
	case errors.Is(err, sql.ErrNoRows) && !replace:
		existing, findErr := q.FindActiveBlocklistEntry(ctx, commodoredb.FindActiveBlocklistEntryParams{EntryType: string(add.entryType), Value: add.value})
		if findErr == nil {
			return blocklistRow(existing), false, nil
		}
		if !errors.Is(findErr, sql.ErrNoRows) {
			return blocklistRow{}, false, findErr
		}
		// The existing entry has expired: renew it with this reason.
		fallthrough
	case errors.Is(err, sql.ErrNoRows):
		var updated commodoredb.UpdateBlocklistEntryRow
		updated, err = q.UpdateBlocklistEntry(ctx, commodoredb.UpdateBlocklistEntryParams{
			Reason: add.reason, CreatedBy: add.actor, ExpiresAt: add.expiresAt, SourceTenantID: add.sourceTenant, Cause: cause,
			EntryType: string(add.entryType), Value: add.value,
		})
		row, action = blocklistRow(updated), "updated"
	}
	if err != nil {
		return blocklistRow{}, false, err
	}
	if err = q.RecordBlocklistAudit(ctx, commodoredb.RecordBlocklistAuditParams{
		EntryID: row.ID, EntryType: row.EntryType, Value: row.Value, Action: action, Actor: add.actor,
		Reason: add.reason, ExpiresAt: row.ExpiresAt, SourceTenantID: row.SourceTenantID, Cause: row.Cause,
	}); err != nil {
		return blocklistRow{}, false, err
	}
	return row, created, nil
}

func optionalTenantUUID(raw string) (sql.NullString, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return sql.NullString{}, nil
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return sql.NullString{}, status.Error(codes.InvalidArgument, "source_tenant_id must be a UUID")
	}
	return sql.NullString{String: parsed.String(), Valid: true}, nil
}

// AdminAddBlocklistEntry adds or replaces one platform blocklist entry.
func (s *CommodoreServer) AdminAddBlocklistEntry(ctx context.Context, req *commodorepb.AdminAddBlocklistEntryRequest) (*commodorepb.AdminAddBlocklistEntryResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	entryType, err := blocklist.ParseType(req.GetEntryType())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	value, err := blocklist.Normalize(entryType, req.GetValue())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	expiresAt := sql.NullTime{}
	if req.GetExpiresAt() != nil {
		at := req.GetExpiresAt().AsTime()
		if !at.After(time.Now()) {
			return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future")
		}
		expiresAt = sql.NullTime{Time: at, Valid: true}
	}
	sourceTenant, err := optionalTenantUUID(req.GetSourceTenantId())
	if err != nil {
		return nil, err
	}
	var response *commodorepb.AdminAddBlocklistEntryResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		row, created, txErr := addBlocklistEntryTx(ctx, commodoredb.New(tx), blocklistAdd{
			entryType: entryType, value: value, reason: reason, actor: middleware.GetUserID(ctx),
			expiresAt: expiresAt, sourceTenant: sourceTenant,
		}, true)
		if txErr != nil {
			return txErr
		}
		response = &commodorepb.AdminAddBlocklistEntryResponse{Entry: blocklistEntryProto(row), Created: created}
		return s.enqueueOperatorActionTx(ctx, tx, "blocklist_entry", row.ID, &ipcpb.OperatorActionEvent{
			Action: "blocklist_entry_added", Subject: row.EntryType, TenantId: row.SourceTenantID.String,
			ExpiresAt: response.GetEntry().GetExpiresAt(),
		})
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_add_blocklist_entry"), err,
			"Failed to add blocklist entry", status.Error(codes.Internal, "failed to add blocklist entry"))
	}
	return response, nil
}

// AdminListBlocklistEntries lists entries newest first.
func (s *CommodoreServer) AdminListBlocklistEntries(ctx context.Context, req *commodorepb.AdminListBlocklistEntriesRequest) (*commodorepb.AdminListBlocklistEntriesResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	entryType := ""
	if strings.TrimSpace(req.GetEntryType()) != "" {
		parsed, err := blocklist.ParseType(req.GetEntryType())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		entryType = string(parsed)
	}
	limit := req.GetLimit()
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 500 {
		return nil, status.Error(codes.InvalidArgument, "limit must be 1..500")
	}
	beforeAt, beforeID := sql.NullTime{}, uuid.Nil.String()
	if req.GetBefore() != "" {
		cursor, err := pagination.DecodeCursor(req.GetBefore())
		if err != nil || cursor == nil || cursor.IsSortKey {
			return nil, status.Error(codes.InvalidArgument, "before must be a blocklist cursor")
		}
		id, err := uuid.Parse(cursor.ID)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "before cursor must contain an entry UUID")
		}
		beforeAt, beforeID = sql.NullTime{Time: cursor.Timestamp, Valid: true}, id.String()
	}
	rows, err := commodoredb.New(s.db).ListBlocklistEntries(ctx, commodoredb.ListBlocklistEntriesParams{
		EntryType: entryType, IncludeExpired: req.GetIncludeExpired(), BeforeAt: beforeAt, BeforeID: beforeID, RowLimit: limit + 1,
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_list_blocklist"), err,
			"Failed to list blocklist", status.Error(codes.Internal, "failed to list blocklist"))
	}
	out := &commodorepb.AdminListBlocklistEntriesResponse{HasMore: len(rows) > int(limit)}
	if out.HasMore {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = pagination.EncodeCursor(last.CreatedAt, last.ID)
	}
	for _, row := range rows {
		entry := blocklistEntryProto(blocklistRow{
			ID: row.ID, EntryType: row.EntryType, Value: row.Value, Reason: row.Reason, CreatedBy: row.CreatedBy,
			CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt, SourceTenantID: row.SourceTenantID,
		})
		entry.HitCount = row.HitCount
		if row.LastHitAt.Valid {
			entry.LastHitAt = timestamppb.New(row.LastHitAt.Time)
		}
		out.Entries = append(out.Entries, entry)
	}
	return out, nil
}

// AdminRemoveBlocklistEntry deletes one entry and audits the removal.
func (s *CommodoreServer) AdminRemoveBlocklistEntry(ctx context.Context, req *commodorepb.AdminRemoveBlocklistEntryRequest) (*commodorepb.AdminRemoveBlocklistEntryResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.GetId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "id must be a UUID")
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	var response *commodorepb.AdminRemoveBlocklistEntryResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		removed, txErr := q.DeleteBlocklistEntry(ctx, id.String())
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "blocklist entry not found")
		}
		if txErr != nil {
			return txErr
		}
		if txErr = q.RecordBlocklistAudit(ctx, commodoredb.RecordBlocklistAuditParams{
			EntryID: removed.ID, EntryType: removed.EntryType, Value: removed.Value, Action: "removed",
			Actor: middleware.GetUserID(ctx), Reason: reason, ExpiresAt: removed.ExpiresAt, Cause: removed.Cause, SourceTenantID: removed.SourceTenantID,
		}); txErr != nil {
			return txErr
		}
		response = &commodorepb.AdminRemoveBlocklistEntryResponse{Entry: blocklistEntryProto(blocklistRow(removed))}
		return s.enqueueOperatorActionTx(ctx, tx, "blocklist_entry", removed.ID, &ipcpb.OperatorActionEvent{
			Action: "blocklist_entry_removed", Subject: removed.EntryType, TenantId: removed.SourceTenantID.String,
		})
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_remove_blocklist_entry"), err,
			"Failed to remove blocklist entry", status.Error(codes.Internal, "failed to remove blocklist entry"))
	}
	return response, nil
}

// AdminBlockTenantIdentifiers blocks a tenant's wallet addresses, mailboxes
// and the publisher addresses the caller collected for it. Existing entries
// are kept as they are.
func (s *CommodoreServer) AdminBlockTenantIdentifiers(ctx context.Context, req *commodorepb.AdminBlockTenantIdentifiersRequest) (*commodorepb.AdminBlockTenantIdentifiersResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	tenantID := tenant.String()
	if tenantID == s.systemTenantID.String() {
		return nil, status.Error(codes.FailedPrecondition, "the system tenant's identifiers cannot be blocked")
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	actor := middleware.GetUserID(ctx)
	var response *commodorepb.AdminBlockTenantIdentifiersResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		response = &commodorepb.AdminBlockTenantIdentifiersResponse{}
		q := commodoredb.New(tx)
		identifiers, txErr := q.ListTenantBlockableIdentifiers(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		adds := make([]blocklistAdd, 0, len(identifiers)+len(req.GetPublisherAddresses())+len(req.GetCardFingerprints()))
		for _, identifier := range identifiers {
			entryType := blocklist.Type(identifier.EntryType)
			value, normErr := blocklist.Normalize(entryType, identifier.Value)
			if normErr != nil {
				response.Skipped = append(response.Skipped, fmt.Sprintf("%s %q: %v", entryType, identifier.Value, normErr))
				continue
			}
			adds = append(adds, blocklistAdd{entryType: entryType, value: value})
		}
		seen := map[string]bool{}
		for _, address := range req.GetPublisherAddresses() {
			value, normErr := blocklist.Normalize(blocklist.PublisherCIDR, address)
			if normErr != nil {
				response.Skipped = append(response.Skipped, fmt.Sprintf("publisher_cidr %q: %v", address, normErr))
				continue
			}
			if !seen[value] {
				seen[value] = true
				adds = append(adds, blocklistAdd{entryType: blocklist.PublisherCIDR, value: value})
			}
		}
		for _, fingerprint := range req.GetCardFingerprints() {
			fingerprint = strings.TrimSpace(fingerprint)
			if fingerprint == "" {
				continue
			}
			value, normErr := blocklist.Normalize(blocklist.CardFingerprint, fingerprint)
			if normErr != nil {
				response.Skipped = append(response.Skipped, fmt.Sprintf("card_fingerprint: %v", normErr))
				continue
			}
			if !seen["card:"+value] {
				seen["card:"+value] = true
				adds = append(adds, blocklistAdd{entryType: blocklist.CardFingerprint, value: value})
			}
		}
		for _, add := range adds {
			add.reason, add.actor = reason, actor
			add.sourceTenant = sql.NullString{String: tenantID, Valid: true}
			row, created, addErr := addBlocklistEntryTx(ctx, q, add, false)
			if addErr != nil {
				return addErr
			}
			if created {
				response.Added = append(response.Added, blocklistEntryProto(row))
			} else {
				response.Existing = append(response.Existing, blocklistEntryProto(row))
			}
		}
		if txErr = q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
			TenantID: tenantID, ActorUserID: actor, TargetID: tenantID, Action: "tenant_identifiers_blocked",
			Reason: fmt.Sprintf("%s (%d added)", reason, len(response.Added)),
		}); txErr != nil || len(response.Added) == 0 {
			return txErr
		}
		return s.enqueueOperatorActionTx(ctx, tx, "tenant", tenantID, &ipcpb.OperatorActionEvent{
			Action: "tenant_identifiers_blocked", TenantId: tenantID, Count: uint32(len(response.Added)),
		})
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_block_tenant_identifiers"), err,
			"Failed to block tenant identifiers", status.Error(codes.Internal, "failed to block tenant identifiers"))
	}
	return response, nil
}

// ListEnforcedBlocklist returns unexpired entries of the requested types for
// a caching enforcement point. Service credentials only.
func (s *CommodoreServer) ListEnforcedBlocklist(ctx context.Context, req *commodorepb.ListEnforcedBlocklistRequest) (*commodorepb.ListEnforcedBlocklistResponse, error) {
	if len(req.GetEntryTypes()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "entry_types is required")
	}
	types := make([]string, 0, len(req.GetEntryTypes()))
	for _, raw := range req.GetEntryTypes() {
		parsed, err := blocklist.ParseType(raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if !slices.Contains(types, string(parsed)) {
			types = append(types, string(parsed))
		}
	}
	slices.Sort(types)
	q := commodoredb.New(s.db)
	out := &commodorepb.ListEnforcedBlocklistResponse{}
	for _, entryType := range types {
		err := eachActiveBlocklistValue(ctx, q, entryType, func(row commodoredb.ListActiveBlocklistValuesRow) bool {
			out.Entries = append(out.Entries, &commodorepb.EnforcedBlocklistEntry{Id: row.ID, EntryType: row.EntryType, Value: row.Value})
			return true
		})
		if err != nil {
			return nil, failRequest(ctx, s.logger.WithField("operation", "list_enforced_blocklist"), err,
				"Failed to list enforced blocklist", status.Error(codes.Unavailable, "blocklist unavailable"))
		}
	}
	return out, nil
}

// blocklistValuePageSize bounds each read of one type's unexpired entries.
const blocklistValuePageSize = 500

// eachActiveBlocklistValue calls visit with every unexpired entry of entryType
// in value order, reading them a page at a time, until visit returns false.
func eachActiveBlocklistValue(ctx context.Context, q *commodoredb.Queries, entryType string, visit func(commodoredb.ListActiveBlocklistValuesRow) bool) error {
	after := ""
	for {
		rows, err := q.ListActiveBlocklistValues(ctx, commodoredb.ListActiveBlocklistValuesParams{
			EntryType: entryType, AfterValue: after, RowLimit: blocklistValuePageSize,
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !visit(row) {
				return nil
			}
		}
		if len(rows) < blocklistValuePageSize {
			return nil
		}
		after = rows[len(rows)-1].Value
	}
}

// CheckBlocklist answers whether one value is blocked. Service credentials only.
func (s *CommodoreServer) CheckBlocklist(ctx context.Context, req *commodorepb.CheckBlocklistRequest) (*commodorepb.CheckBlocklistResponse, error) {
	entryType, err := blocklist.ParseType(req.GetEntryType())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	value := strings.TrimSpace(req.GetValue())
	if value == "" {
		return nil, status.Error(codes.InvalidArgument, "value is required")
	}
	q := commodoredb.New(s.db)
	var entryID string
	switch entryType {
	case blocklist.PublisherCIDR, blocklist.SignupCIDR:
		entryID, err = blockedAddress(ctx, q, entryType, value)
	case blocklist.TargetHost, blocklist.EmailDomain, blocklist.ReferrerHost:
		entryID, err = blockedHost(ctx, q, entryType, value)
	case blocklist.Email:
		entryID, err = blockedEmail(ctx, q, value)
	default:
		normalized, normErr := blocklist.Normalize(entryType, value)
		if normErr != nil {
			return nil, status.Error(codes.InvalidArgument, normErr.Error())
		}
		entryID, err = blockedExact(ctx, q, entryType, normalized)
	}
	if errors.Is(err, hostname.ErrInvalid) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "check_blocklist"), err,
			"Failed to check blocklist", status.Error(codes.Unavailable, "blocklist unavailable"))
	}
	s.countBlocklistHit(entryID)
	return &commodorepb.CheckBlocklistResponse{Blocked: entryID != "", EntryId: entryID}, nil
}

// blockedExact returns the unexpired entry of exactly this canonical value.
func blockedExact(ctx context.Context, q *commodoredb.Queries, entryType blocklist.Type, value string) (string, error) {
	row, err := q.FindActiveBlocklistEntry(ctx, commodoredb.FindActiveBlocklistEntryParams{EntryType: string(entryType), Value: value})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return row.ID, nil
}

// blockedAddress returns the unexpired CIDR entry containing address. An
// empty or unparsable address matches nothing.
func blockedAddress(ctx context.Context, q *commodoredb.Queries, entryType blocklist.Type, address string) (string, error) {
	if strings.TrimSpace(address) == "" {
		return "", nil
	}
	var match string
	err := eachActiveBlocklistValue(ctx, q, string(entryType), func(row commodoredb.ListActiveBlocklistValuesRow) bool {
		prefix, parseErr := netip.ParsePrefix(row.Value)
		if parseErr != nil {
			return true
		}
		if _, ok := blocklist.AddressInPrefixes([]netip.Prefix{prefix}, address); ok {
			match = row.ID
			return false
		}
		return true
	})
	return match, err
}

// blockedHost returns the unexpired host entry that host equals or is a
// subdomain of. A host without a canonical form is an error that matches
// hostname.ErrInvalid.
func blockedHost(ctx context.Context, q *commodoredb.Queries, entryType blocklist.Type, host string) (string, error) {
	if strings.TrimSpace(host) == "" {
		return "", nil
	}
	if _, err := hostname.Normalize(host); err != nil {
		return "", err
	}
	var match string
	err := eachActiveBlocklistValue(ctx, q, string(entryType), func(row commodoredb.ListActiveBlocklistValuesRow) bool {
		if blocklist.HostMatches(row.Value, host) {
			match = row.ID
			return false
		}
		return true
	})
	return match, err
}

// blockedEmail returns the unexpired entry for the address's mailbox or for
// its domain or a parent domain. An address without a canonical form is an error
// that matches hostname.ErrInvalid.
func blockedEmail(ctx context.Context, q *commodoredb.Queries, address string) (string, error) {
	address, err := hostname.NormalizeAddress(address)
	if err != nil {
		return "", err
	}
	rows, err := q.FindBlockedEmailEntries(ctx, commodoredb.FindBlockedEmailEntriesParams{
		Address: address, Domains: blocklist.DomainSuffixes(address[strings.LastIndex(address, "@")+1:]),
	})
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if blocklist.Type(row.EntryType) == blocklist.EmailDomain {
			if blocklist.EmailDomainMatches(row.Value, address) {
				return row.ID, nil
			}
			continue
		}
		stored, normErr := hostname.NormalizeAddress(row.Value)
		if row.Value == row.Mailbox || (normErr == nil && (stored == row.Mailbox || stored == address)) {
			return row.ID, nil
		}
	}
	return "", nil
}

// observeBlocklistRefusal logs and counts one refusal.
func (s *CommodoreServer) observeBlocklistRefusal(entryType blocklist.Type, point, entryID string, fields logging.Fields) {
	s.countBlocklistHit(entryID)
	if s.metrics != nil && s.metrics.BlocklistRefusals != nil {
		s.metrics.BlocklistRefusals.WithLabelValues(string(entryType), point).Inc()
	}
	if s.logger == nil {
		return
	}
	entry := s.logger.WithFields(logging.Fields{"blocklist_type": string(entryType), "blocklist_entry_id": entryID, "enforcement_point": point})
	if fields != nil {
		entry = entry.WithFields(fields)
	}
	entry.Warn("Refused by the platform blocklist")
}

// refuseBlockedWallet refuses a normalized wallet address that is blocked.
func (s *CommodoreServer) refuseBlockedWallet(ctx context.Context, walletAddress string) error {
	entryID, err := blockedExact(ctx, commodoredb.New(s.db), blocklist.WalletAddress, walletAddress)
	if err != nil {
		return status.Error(codes.Unavailable, "blocklist unavailable")
	}
	if entryID == "" {
		return nil
	}
	s.observeBlocklistRefusal(blocklist.WalletAddress, blocklistPointWallet, entryID, logging.Fields{"wallet_address": walletAddress})
	return grpcutil.SignupRefusedError()
}

// refuseBlockedSignupAddress refuses an account creation from a blocked
// network or one on an unexpired sign-up network list. An unknown client
// address is not refused.
func (s *CommodoreServer) refuseBlockedSignupAddress(ctx context.Context, clientIP string) error {
	entryID, err := blockedAddress(ctx, commodoredb.New(s.db), blocklist.SignupCIDR, clientIP)
	if err != nil {
		return status.Error(codes.Unavailable, "blocklist unavailable")
	}
	if entryID != "" {
		s.observeBlocklistRefusal(blocklist.SignupCIDR, blocklistPointSignup, entryID, logging.Fields{"client_ip": clientIP})
		return grpcutil.NetworkRefusedError()
	}
	list, err := listedSignupNetwork(ctx, commodoredb.New(s.db), clientIP)
	if err != nil {
		return status.Error(codes.Unavailable, "blocklist unavailable")
	}
	if list == "" {
		return nil
	}
	s.observeBlocklistRefusal(blocklist.SignupCIDR, blocklistPointSignupNetworkList, list, logging.Fields{"client_ip": clientIP})
	return grpcutil.NetworkRefusedError()
}

// refuseBlockedSignupEmail refuses a sign-up whose mailbox or domain is blocked.
func (s *CommodoreServer) refuseBlockedSignupEmail(ctx context.Context, email string) error {
	entryID, err := blockedEmail(ctx, commodoredb.New(s.db), email)
	if errors.Is(err, hostname.ErrInvalid) {
		return status.Error(codes.InvalidArgument, "enter a valid email address")
	}
	if err != nil {
		return status.Error(codes.Unavailable, "blocklist unavailable")
	}
	if entryID == "" {
		return nil
	}
	s.observeBlocklistRefusal(blocklist.Email, blocklistPointSignup, entryID, logging.Fields{"email": emailpkg.RedactAddress(email)})
	return grpcutil.SignupRefusedError()
}

// requestClientIP is the end-user address Gateway forwarded in x-client-ip,
// already resolved through its trusted proxies and Cloudflare.
func requestClientIP(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	if ips := md.Get("x-client-ip"); len(ips) > 0 {
		return strings.TrimSpace(ips[0])
	}
	return ""
}

// refuseBlockedTargetURI refuses a customer-supplied address whose host is
// blocked. admitCustomerAddress calls it for a new address, and a handler that
// puts a stored address back to use calls it directly.
func (s *CommodoreServer) refuseBlockedTargetURI(ctx context.Context, point, rawURI string) error {
	host := blocklist.URIHost(rawURI)
	if host == "" {
		return nil
	}
	entryID, err := blockedHost(ctx, commodoredb.New(s.db), blocklist.TargetHost, host)
	if errors.Is(err, hostname.ErrInvalid) {
		return status.Error(codes.InvalidArgument, "destination host is not a valid name")
	}
	if err != nil {
		return status.Error(codes.Unavailable, "blocklist unavailable")
	}
	if entryID == "" {
		return nil
	}
	s.observeBlocklistRefusal(blocklist.TargetHost, point, entryID, logging.Fields{"host": host})
	return status.Error(codes.PermissionDenied, "destination host is not allowed on this platform")
}
