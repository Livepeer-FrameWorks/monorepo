package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// maxErasureSettlementReason bounds a reason, which stays with the request.
const maxErasureSettlementReason = 512

// erasureSettlement is one decision about abuse that an operator settled for an
// erasure, as the request stores it.
type erasureSettlement struct {
	Blocker   string    `json:"blocker"`
	Reason    string    `json:"reason"`
	SettledBy string    `json:"settled_by"`
	SettledAt time.Time `json:"settled_at"`
}

func parseErasureSettlements(stored json.RawMessage) ([]erasureSettlement, error) {
	var settlements []erasureSettlement
	if err := json.Unmarshal(stored, &settlements); err != nil {
		return nil, fmt.Errorf("read the settled blockers: %w", err)
	}
	return settlements, nil
}

// cardFingerprintSource reads the cards that verified an account at Purser.
type cardFingerprintSource interface {
	AdminListTenantCardFingerprints(ctx context.Context, req *purserpb.AdminListTenantCardFingerprintsRequest) (*purserpb.AdminListTenantCardFingerprintsResponse, error)
}

// erasureCardFingerprints returns the account's cards, so a blocked card is
// recognized while Purser still has it. Purser shows them to an operator only;
// the worker has no session and relies on what the request found.
func (s *CommodoreServer) erasureCardFingerprints(ctx context.Context, tenantID string) ([]string, error) {
	if byOperator := middleware.RequirePlatformOperatorJWT(ctx) == nil; !byOperator {
		return nil, nil
	}
	if s.cardFingerprints == nil {
		return nil, status.Error(codes.Unavailable, "purser must name the account's cards, to find blocklist entries of them")
	}
	cards, err := s.cardFingerprints.AdminListTenantCardFingerprints(ctx, &purserpb.AdminListTenantCardFingerprintsRequest{TenantId: tenantID})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "ask purser for the account's cards: %v", err)
	}
	return cards.GetCardFingerprints(), nil
}

// openErasureBlockers leaves out the blockers that an operator settled.
func openErasureBlockers(blockers []*erasurepb.ErasureBlocker, settled []erasureSettlement) []*erasurepb.ErasureBlocker {
	return slices.DeleteFunc(blockers, func(blocker *erasurepb.ErasureBlocker) bool {
		return blocker.GetName() != "" && slices.ContainsFunc(settled, func(s erasureSettlement) bool { return s.Blocker == blocker.GetName() })
	})
}

// settleErasureBlockers checks the settlements of a request against the
// blockers that are open. Each settlement must name one of them.
func settleErasureBlockers(asked []*commodorepb.ErasureSettlement, open []*erasurepb.ErasureBlocker, operatorID string, now time.Time) ([]erasureSettlement, error) {
	settled := []erasureSettlement{}
	for _, settlement := range asked {
		name, reason := strings.TrimSpace(settlement.GetBlocker()), strings.TrimSpace(settlement.GetReason())
		switch {
		case name == "":
			return nil, status.Error(codes.InvalidArgument, "a settlement must name its blocker")
		case reason == "" || len(reason) > maxErasureSettlementReason:
			return nil, status.Errorf(codes.InvalidArgument, "the settlement of %s needs a reason of 1 to %d characters", name, maxErasureSettlementReason)
		case strings.Contains(reason, "@"):
			return nil, status.Errorf(codes.InvalidArgument, "the reason for settling %s is kept after the erasure and must not contain an e-mail address", name)
		case slices.ContainsFunc(settled, func(s erasureSettlement) bool { return s.Blocker == name }):
			return nil, status.Errorf(codes.InvalidArgument, "%s is settled twice", name)
		case !slices.ContainsFunc(open, func(b *erasurepb.ErasureBlocker) bool { return b.GetName() == name }):
			return nil, status.Errorf(codes.InvalidArgument, "%s is not a decision about abuse that blocks this erasure", name)
		}
		settled = append(settled, erasureSettlement{Blocker: name, Reason: reason, SettledBy: operatorID, SettledAt: now.UTC()})
	}
	return settled, nil
}

// settleRecordedErasure adds settlements to a request that exists, for
// decisions about abuse that were made after it.
func (s *CommodoreServer) settleRecordedErasure(ctx context.Context, tenantID string, asked []*commodorepb.ErasureSettlement) error {
	open, err := s.erasureBlockers(ctx, tenantID)
	if err != nil {
		return status.Errorf(codes.Internal, "check what blocks the erasure: %v", err)
	}
	settled, err := settleErasureBlockers(asked, open, middleware.GetUserID(ctx), time.Now())
	if err != nil {
		return err
	}
	stored, err := json.Marshal(settled)
	if err != nil {
		return err
	}
	return commodoredb.New(s.db).SettleAccountErasureBlockers(ctx, commodoredb.SettleAccountErasureBlockersParams{TenantID: tenantID, SettledBlockers: stored})
}

func erasureSettlementsProto(settlements []erasureSettlement) []*commodorepb.ErasureSettlement {
	out := make([]*commodorepb.ErasureSettlement, 0, len(settlements))
	for _, settlement := range settlements {
		out = append(out, &commodorepb.ErasureSettlement{
			Blocker: settlement.Blocker, Reason: settlement.Reason, SettledBy: settlement.SettledBy, SettledAt: timestamppb.New(settlement.SettledAt),
		})
	}
	return out
}
