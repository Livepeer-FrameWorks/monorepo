package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// signupNetworkListMaxLifetime bounds how long a list refuses sign-ups
	// without a refresh.
	signupNetworkListMaxLifetime = 7 * 24 * time.Hour
	signupNetworkListMaxNetworks = 20000
	// A wider network in a bulk list is far more likely a mistake than a
	// decision. An operator can still add one as a signup_cidr entry.
	signupNetworkListMinBitsIPv4 = 16
	signupNetworkListMinBitsIPv6 = 32

	signupNetworkListAuditType = "signup_network_list"
)

var signupNetworkListName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func normalizeSignupNetworks(raw []string) ([]string, error) {
	if len(raw) > signupNetworkListMaxNetworks {
		return nil, status.Errorf(codes.InvalidArgument, "networks must have at most %d entries", signupNetworkListMaxNetworks)
	}
	networks := make([]string, 0, len(raw))
	for _, value := range raw {
		prefix, err := blocklist.ParsePrefix(value)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		minBits := signupNetworkListMinBitsIPv6
		if prefix.Addr().Is4() {
			minBits = signupNetworkListMinBitsIPv4
		}
		if prefix.Bits() < minBits {
			return nil, status.Errorf(codes.InvalidArgument, "network %s is wider than /%d", prefix, minBits)
		}
		networks = append(networks, prefix.String())
	}
	slices.Sort(networks)
	networks = slices.Compact(networks)
	if len(networks) == 0 {
		return nil, status.Error(codes.InvalidArgument, "networks is required; remove the list to stop refusing sign-ups")
	}
	return networks, nil
}

func signupNetworkListProto(row commodoredb.SetSignupNetworkListRow) *commodorepb.SignupNetworkList {
	return &commodorepb.SignupNetworkList{
		Name: row.Name, NetworkCount: row.NetworkCount, Reason: row.Reason, UpdatedBy: row.UpdatedBy,
		UpdatedAt: timestamppb.New(row.UpdatedAt), ExpiresAt: timestamppb.New(row.ExpiresAt),
	}
}

// auditSignupNetworkListTx records the list's name and size, not its networks.
func auditSignupNetworkListTx(ctx context.Context, q *commodoredb.Queries, row commodoredb.SetSignupNetworkListRow, action, actor, reason string) error {
	return q.RecordBlocklistAudit(ctx, commodoredb.RecordBlocklistAuditParams{
		EntryID: row.ID, EntryType: signupNetworkListAuditType, Value: fmt.Sprintf("%s (%d networks)", row.Name, row.NetworkCount),
		Action: action, Actor: actor, Reason: reason, ExpiresAt: sql.NullTime{Time: row.ExpiresAt, Valid: true}, Cause: blockedForAbuse,
	})
}

// AdminSetSignupNetworkList replaces one named list of networks that may not
// create accounts. Only platform-operator JWTs may call it.
func (s *CommodoreServer) AdminSetSignupNetworkList(ctx context.Context, req *commodorepb.AdminSetSignupNetworkListRequest) (*commodorepb.AdminSetSignupNetworkListResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.GetName())
	if !signupNetworkListName.MatchString(name) {
		return nil, status.Error(codes.InvalidArgument, "name must be 1..63 lowercase letters, digits or hyphens")
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	now := time.Now()
	if req.GetExpiresAt() == nil || !req.GetExpiresAt().AsTime().After(now) || req.GetExpiresAt().AsTime().After(now.Add(signupNetworkListMaxLifetime)) {
		return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future and at most 7 days ahead")
	}
	networks, err := normalizeSignupNetworks(req.GetNetworks())
	if err != nil {
		return nil, err
	}
	actor := middleware.GetUserID(ctx)
	var row commodoredb.SetSignupNetworkListRow
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		var txErr error
		row, txErr = q.SetSignupNetworkList(ctx, commodoredb.SetSignupNetworkListParams{
			Name: name, Networks: networks, Reason: reason, UpdatedBy: actor, ExpiresAt: req.GetExpiresAt().AsTime(),
		})
		if txErr != nil {
			return txErr
		}
		if txErr = auditSignupNetworkListTx(ctx, q, row, "updated", actor, reason); txErr != nil {
			return txErr
		}
		return s.enqueueOperatorActionTx(ctx, tx, "signup_list", row.ID, &ipcpb.OperatorActionEvent{
			Action: "signup_list_set", Count: uint32(len(networks)), ExpiresAt: req.GetExpiresAt(),
		})
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_set_signup_network_list"), err,
			"Failed to set sign-up network list", status.Error(codes.Internal, "failed to set sign-up network list"))
	}
	return &commodorepb.AdminSetSignupNetworkListResponse{List: signupNetworkListProto(row)}, nil
}

// AdminListSignupNetworkLists lists every list, expired ones included.
func (s *CommodoreServer) AdminListSignupNetworkLists(ctx context.Context, _ *commodorepb.AdminListSignupNetworkListsRequest) (*commodorepb.AdminListSignupNetworkListsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	rows, err := commodoredb.New(s.db).ListSignupNetworkLists(ctx)
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_list_signup_network_lists"), err,
			"Failed to list sign-up network lists", status.Error(codes.Internal, "failed to list sign-up network lists"))
	}
	out := &commodorepb.AdminListSignupNetworkListsResponse{}
	for _, row := range rows {
		out.Lists = append(out.Lists, signupNetworkListProto(commodoredb.SetSignupNetworkListRow(row)))
	}
	return out, nil
}

// AdminRemoveSignupNetworkList deletes one list and audits the removal.
func (s *CommodoreServer) AdminRemoveSignupNetworkList(ctx context.Context, req *commodorepb.AdminRemoveSignupNetworkListRequest) (*commodorepb.AdminRemoveSignupNetworkListResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason is required")
	}
	var row commodoredb.SetSignupNetworkListRow
	err := s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		removed, txErr := q.DeleteSignupNetworkList(ctx, strings.TrimSpace(req.GetName()))
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "sign-up network list not found")
		}
		if txErr != nil {
			return txErr
		}
		row = commodoredb.SetSignupNetworkListRow(removed)
		if txErr = auditSignupNetworkListTx(ctx, q, row, "removed", middleware.GetUserID(ctx), reason); txErr != nil {
			return txErr
		}
		return s.enqueueOperatorActionTx(ctx, tx, "signup_list", row.ID, &ipcpb.OperatorActionEvent{Action: "signup_list_removed"})
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_remove_signup_network_list"), err,
			"Failed to remove sign-up network list", status.Error(codes.Internal, "failed to remove sign-up network list"))
	}
	return &commodorepb.AdminRemoveSignupNetworkListResponse{List: signupNetworkListProto(row)}, nil
}

// listedSignupNetwork returns the name of the unexpired list that contains
// address, or "". An empty or unparsable address matches nothing.
func listedSignupNetwork(ctx context.Context, q *commodoredb.Queries, address string) (string, error) {
	addr, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(address), "[]"))
	if err != nil {
		return "", nil //nolint:nilerr // an unparsable address is on no list
	}
	name, err := q.FindSignupNetworkList(ctx, addr.Unmap().WithZone("").String())
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}
