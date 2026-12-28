package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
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
// erasure, or one store that an operator confirmed to hold nothing of the account
// any more, as the request stores it.
type erasureSettlement struct {
	// Blocker is the name of a blocker, or the step whose store is confirmed.
	Blocker   string    `json:"blocker"`
	Reason    string    `json:"reason"`
	SettledBy string    `json:"settled_by"`
	SettledAt time.Time `json:"settled_at"`
	// Checked are the backup locations that the CLI listed.
	Checked []string `json:"checked_locations,omitempty"`
	// SupersededAt ends a confirmation, because the account was erased again.
	SupersededAt *time.Time `json:"superseded_at,omitempty"`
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

// settleErasure checks the settlements of a request. Each must name a blocker
// that is open, or a service of the recorded erasure that an operator can confirm
// now. There is no way to confirm several at once.
func settleErasure(asked []*commodorepb.ErasureSettlement, open []*erasurepb.ErasureBlocker, services []commodoredb.ListAccountErasureServicesRow, stored []erasureSettlement, operatorID string, now time.Time) ([]erasureSettlement, error) {
	settled := []erasureSettlement{}
	for _, settlement := range asked {
		name, reason := strings.TrimSpace(settlement.GetBlocker()), strings.TrimSpace(settlement.GetReason())
		switch {
		case name == "":
			return nil, status.Error(codes.InvalidArgument, "a settlement must name its blocker or service")
		case reason == "" || len(reason) > maxErasureSettlementReason:
			return nil, status.Errorf(codes.InvalidArgument, "the settlement of %s needs a reason of 1 to %d characters", name, maxErasureSettlementReason)
		case strings.Contains(reason, "@"):
			return nil, status.Errorf(codes.InvalidArgument, "the reason for settling %s is kept after the erasure and must not contain an e-mail address", name)
		case slices.ContainsFunc(settled, func(s erasureSettlement) bool { return s.Blocker == name }):
			return nil, status.Errorf(codes.InvalidArgument, "%s is settled twice", name)
		}
		entry := erasureSettlement{Blocker: name, Reason: reason, SettledBy: operatorID, SettledAt: now.UTC()}
		if !slices.ContainsFunc(open, func(b *erasurepb.ErasureBlocker) bool { return b.GetName() == name }) {
			if err := confirmable(name, services, stored); err != nil {
				return nil, err
			}
			if name == erasureStoreBackups {
				for _, location := range settlement.GetCheckedLocations() {
					if location = strings.TrimSpace(location); location == "" || len(location) > maxErasureSettlementReason || strings.Contains(location, "@") {
						return nil, status.Error(codes.InvalidArgument, "a checked backup location is empty, too long or contains @")
					}
					entry.Checked = append(entry.Checked, location)
				}
				if len(entry.Checked) == 0 {
					return nil, status.Error(codes.InvalidArgument, "backups are confirmed only with the locations that were listed; use --backups")
				}
			}
		}
		settled = append(settled, entry)
	}
	return settled, nil
}

// erasureStoreBackups is the step that the CLI checks before it is confirmed.
const erasureStoreBackups = "backups"

// confirmable reports why an operator cannot confirm the step now. A store can
// be confirmed only after every service has erased the account and the recount
// found nothing: until then it can still receive more. A service that Commodore
// cannot call is confirmed while the others wait for it.
func confirmable(name string, services []commodoredb.ListAccountErasureServicesRow, stored []erasureSettlement) error {
	at := slices.IndexFunc(services, func(service commodoredb.ListAccountErasureServicesRow) bool { return service.Service == name })
	if at < 0 {
		steps, err := tenantErasureSteps()
		if err != nil {
			return status.Errorf(codes.Internal, "read erasure rules: %v", err)
		}
		if slices.ContainsFunc(steps, func(step tenantErasureStep) bool { return step.name == name }) {
			return status.Errorf(codes.FailedPrecondition, "%s can be confirmed only after every service has erased the account", name)
		}
		return status.Errorf(codes.InvalidArgument, "%s is neither a decision about abuse that blocks this erasure nor something to confirm", name)
	}
	step := services[at]
	if confirmedErasureStep(stored, name) {
		return status.Errorf(codes.FailedPrecondition, "%s is already confirmed", name)
	}
	if step.NeedsConfirmation && step.State == "waiting" {
		return nil
	}
	var open []string
	for _, service := range services {
		if service.Stage <= erasureStageRecount && service.State != "completed" {
			open = append(open, service.Service)
		}
	}
	switch {
	case len(open) > 0:
		return status.Errorf(codes.FailedPrecondition, "%s can be confirmed only after every service has erased the account; not finished: %s", name, strings.Join(open, ", "))
	case step.State != "completed":
		return status.Errorf(codes.FailedPrecondition, "%s has not been asked yet; try again in a few minutes", name)
	case !step.NeedsConfirmation:
		return status.Errorf(codes.FailedPrecondition, "%s needs no confirmation: the platform erased the account there, or does not use it", name)
	}
	return nil
}

// confirmedErasureStep reports whether an operator confirmed the step since the
// account was last erased.
func confirmedErasureStep(settled []erasureSettlement, name string) bool {
	return slices.ContainsFunc(settled, func(s erasureSettlement) bool { return s.Blocker == name && s.SupersededAt == nil })
}

// settleRecordedErasure adds settlements to a request that exists: for decisions
// about abuse that were made after it, and for stores that an operator confirms.
func (s *CommodoreServer) settleRecordedErasure(ctx context.Context, tenantID string, asked []*commodorepb.ErasureSettlement) error {
	open, err := s.erasureBlockers(ctx, tenantID)
	if err != nil {
		return status.Errorf(codes.Internal, "check what blocks the erasure: %v", err)
	}
	return s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		request, txErr := q.LockAccountErasure(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		if request.State == "completed" {
			return status.Error(codes.FailedPrecondition, "the account is already erased")
		}
		stored, txErr := parseErasureSettlements(request.SettledBlockers)
		if txErr != nil {
			return txErr
		}
		services, txErr := q.ListAccountErasureServices(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		settled, txErr := settleErasure(asked, open, services, stored, middleware.GetUserID(ctx), time.Now())
		if txErr != nil {
			return txErr
		}
		all, txErr := json.Marshal(append(stored, settled...))
		if txErr != nil {
			return txErr
		}
		if txErr = q.SettleAccountErasureBlockers(ctx, commodoredb.SettleAccountErasureBlockersParams{TenantID: tenantID, SettledBlockers: all}); txErr != nil {
			return txErr
		}
		for _, entry := range settled {
			if txErr = q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
				TenantID: tenantID, ActorUserID: entry.SettledBy, TargetID: tenantID, Action: "erasure_settled", Reason: entry.Blocker + ": " + entry.Reason,
			}); txErr != nil {
				return txErr
			}
		}
		_, txErr = q.CompleteAccountErasure(ctx, completeErasureParams(tenantID))
		return txErr
	})
}

// eraseWithoutService answers for a step that Commodore has nothing to call for.
// Only an operator can say that nothing of the account is left there.
func (s *CommodoreServer) eraseWithoutService(ctx context.Context, claim tenantErasureClaim) (*erasurepb.EraseTenantDataResponse, error) {
	stores, err := erasure.LoadStores()
	if err != nil {
		return nil, err
	}
	if store := stores.Outside[claim.Service]; store != nil && !slices.Contains(erasuresByIdentity, claim.Service) {
		return erasureserver.OutsideResult{NeedsConfirmation: true, Unconfirmed: []string{"no service can look there"}}.Response(claim.TenantID), nil
	}
	request, err := commodoredb.New(s.dbFor(ctx)).GetAccountErasure(ctx, claim.TenantID)
	if err != nil {
		return nil, err
	}
	settled, err := parseErasureSettlements(request.SettledBlockers)
	if err != nil {
		return nil, err
	}
	if confirmedErasureStep(settled, claim.Service) {
		return erasureserver.OutsideResult{NeedsConfirmation: true, Unconfirmed: []string{"Commodore has no connection to it"}}.Response(claim.TenantID), nil
	}
	reason := &erasurepb.ErasureBlocker{Code: erasureserver.WaitingNotAvailable, Detail: "Commodore has no connection to it; configure its address, or confirm that this platform holds nothing of the account there"}
	return &erasurepb.EraseTenantDataResponse{TenantId: claim.TenantID, WaitingFor: []*erasurepb.ErasureBlocker{reason}, NeedsConfirmation: true}, nil
}

// repeatErasure starts a recorded erasure again, for example after a restore
// brought data of the account back. What an operator confirmed before no longer
// holds, and has to be confirmed again.
func (s *CommodoreServer) repeatErasure(ctx context.Context, tenantID string, settled []erasureSettlement) error {
	closeTenant := s.finishTenantAccountClosure
	if s.closeAtQuartermaster != nil {
		closeTenant = s.closeAtQuartermaster
	}
	// A restored Quartermaster can hold the tenant as active again.
	if err := closeTenant(ctx, tenantID); err != nil {
		return status.Errorf(codes.Unavailable, "close the tenant at Quartermaster: %v", err)
	}
	cells, err := s.tenantMediaCells(ctx, tenantID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "list every media cell of the account: %v", err)
	}
	steps, err := tenantErasureSteps()
	if err != nil {
		return status.Errorf(codes.Internal, "read erasure rules: %v", err)
	}
	return s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		request, txErr := q.LockAccountErasure(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		stored, txErr := parseErasureSettlements(request.SettledBlockers)
		if txErr != nil {
			return txErr
		}
		now := time.Now().UTC()
		for i, entry := range stored {
			if entry.SupersededAt == nil && slices.ContainsFunc(steps, func(step tenantErasureStep) bool { return step.name == entry.Blocker }) {
				stored[i].SupersededAt = &now
			}
		}
		all, txErr := json.Marshal(append(stored, settled...))
		if txErr != nil {
			return txErr
		}
		if txErr = q.RepeatAccountErasure(ctx, commodoredb.RepeatAccountErasureParams{
			TenantID: tenantID, SettledBlockers: all, RepeatedBy: middleware.GetUserID(ctx), MediaCells: cells,
		}); txErr != nil {
			return txErr
		}
		for _, step := range steps {
			if txErr = q.RepeatAccountErasureService(ctx, commodoredb.RepeatAccountErasureServiceParams{TenantID: tenantID, Service: step.name, Stage: step.stage}); txErr != nil {
				return txErr
			}
		}
		return q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
			TenantID: tenantID, ActorUserID: middleware.GetUserID(ctx), TargetID: tenantID, Action: "erasure_repeated", Reason: "the recorded erasure runs again",
		})
	})
}

func erasureSettlementsProto(settlements []erasureSettlement) []*commodorepb.ErasureSettlement {
	out := make([]*commodorepb.ErasureSettlement, 0, len(settlements))
	for _, settlement := range settlements {
		out = append(out, &commodorepb.ErasureSettlement{
			Blocker: settlement.Blocker, Reason: settlement.Reason, SettledBy: settlement.SettledBy, SettledAt: timestamppb.New(settlement.SettledAt), CheckedLocations: settlement.Checked,
		})
		if settlement.SupersededAt != nil {
			out[len(out)-1].SupersededAt = timestamppb.New(*settlement.SupersededAt)
		}
	}
	return out
}
