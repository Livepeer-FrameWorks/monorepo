package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TenantEraser erases one account's data in one service, or in one kind of
// store outside the services.
type TenantEraser interface {
	// Blockers names why the service would refuse to erase the account.
	Blockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error)
	// EraseTenantData erases a bounded part, from resume_at of the last answer.
	// Repeating it is always safe.
	EraseTenantData(ctx context.Context, requestID, tenantID, resumeAt string) (*erasurepb.EraseTenantDataResponse, error)
}

// Steps that are not a service with an eraser of its own.
const (
	erasureStepCommodore = "commodore"
	// erasureStepMedia is every recording, clip, upload and thumbnail of the
	// account, with its files and its rows in Foghorn. Commodore's stream and
	// asset rows name them, so they stay until this step has completed.
	erasureStepMedia   = "media"
	erasureStepRecount = "recount"
	// erasureStoreEdgeFiles is part of the media step.
	erasureStoreEdgeFiles = "edge files"
)

// erasuresByIdentity are the outside systems whose entries are found by the
// addresses, names and customer IDs that the services hold. They are erased
// before the services forget those.
var erasuresByIdentity = []string{"certificate authorities", "chatwoot", "dns providers", "email provider", "listmonk", "mollie", "stripe"}

// erasuresByAddress are those that can hold entries under an e-mail address
// alone.
var erasuresByAddress = []string{"chatwoot", "email provider", "listmonk"}

// A step starts when every step of a lower stage has completed. Quartermaster
// comes before Commodore, so a sign-up with the same address meets either the
// old user or no trace of the account.
const (
	erasureStageServices int16 = iota + 1
	erasureStageBilling
	erasureStageTenant
	erasureStageAccount
	erasureStageRecount
	// erasureStageCopies are backups, logs and other copies outside the services.
	erasureStageCopies
)

const (
	// tenantErasureLease is shorter than the lease of a claim in the database.
	tenantErasureLease = 4 * time.Minute
	// tenantErasureCalls bounds one round of the worker.
	tenantErasureCalls = 1000
	// tenantRecountCall bounds the call to one service of the recount, which asks
	// all of them at the same time within one lease.
	tenantRecountCall = 3 * time.Minute
	// tenantErasureFence is how long the recount waits after the account went on
	// the list whose events consumers drop. They read it every minute.
	tenantErasureFence = 10 * time.Minute
	// tenantErasureRecheck is how often a completed erasure is counted again: a
	// consumer never waits for the list, so one that could not read it, or that
	// reads old events again, can still store something of the account.
	tenantErasureRecheck = 24 * time.Hour
	// tenantRecheckCalls bounds the rechecks of one round, which run one by one.
	tenantRecheckCalls = 20
)

// erasuresRechecked are the services that store what consumers or other services
// send them. Foghorn is left out: its database drops new rows of an erased
// account.
var erasuresRechecked = []string{"bosun", erasureStepCommodore, "lookout", "navigator", "network-observer", "periscope-query", "purser", "quartermaster", "skipper"}

type tenantErasureStep struct {
	name  string
	stage int16
}

func tenantErasureSteps() ([]tenantErasureStep, error) {
	steps := []tenantErasureStep{
		{erasureStepMedia, erasureStageServices},
		{"bosun", erasureStageServices}, {"lookout", erasureStageServices}, {"network-observer", erasureStageServices},
		{"periscope-query", erasureStageServices}, {"skipper", erasureStageServices},
		// Both hold what finds the account in an outside system.
		{"navigator", erasureStageBilling}, {"purser", erasureStageBilling},
		{"quartermaster", erasureStageTenant}, {erasureStepCommodore, erasureStageAccount},
		{erasureStepRecount, erasureStageRecount},
	}
	stores, err := erasure.LoadStores()
	if err != nil {
		return nil, err
	}
	for name, store := range stores.Outside {
		if store.Rule != erasure.RuleDelete || name == erasureStoreEdgeFiles {
			continue
		}
		stage := erasureStageCopies
		if slices.Contains(erasuresByIdentity, name) {
			stage = erasureStageServices
		}
		steps = append(steps, tenantErasureStep{name, stage})
	}
	return steps, nil
}

// tenantErasureBlockers asks every service that can name a reason against
// erasing the account. The answer is by service.
func (s *CommodoreServer) tenantErasureBlockers(ctx context.Context, tenantID string) (map[string][]*erasurepb.ErasureBlocker, error) {
	found := map[string][]*erasurepb.ErasureBlocker{}
	own, err := s.erasureBlockers(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	found[erasureStepCommodore] = own
	for _, service := range []string{"quartermaster", "purser"} {
		eraser := s.erasers[service]
		if eraser == nil {
			return nil, status.Errorf(codes.Unavailable, "%s must confirm that nothing blocks the erasure", service)
		}
		blockers, callErr := eraser.Blockers(ctx, tenantID)
		if callErr != nil {
			return nil, status.Errorf(codes.Unavailable, "ask %s what blocks the erasure: %v", service, callErr)
		}
		found[service] = blockers
	}
	return found, nil
}

func describeErasureBlockers(found map[string][]*erasurepb.ErasureBlocker) string {
	var all []string
	for _, service := range slices.Sorted(maps.Keys(found)) {
		for _, blocker := range found[service] {
			name := blocker.GetName()
			if name == "" {
				name = blocker.GetCode()
			}
			all = append(all, fmt.Sprintf("%s: %s (%s)", service, blocker.GetDetail(), name))
		}
	}
	return strings.Join(all, "; ")
}

// AdminEraseTenant records the request to erase a closed account. The worker
// carries it out.
func (s *CommodoreServer) AdminEraseTenant(ctx context.Context, req *commodorepb.AdminEraseTenantRequest) (*commodorepb.AccountErasure, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	parsed, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	tenantID := parsed.String()
	reference, verification := strings.TrimSpace(req.GetReference()), strings.TrimSpace(req.GetVerificationMethod())
	for field, value := range map[string]string{"reference": reference, "verification_method": verification} {
		switch {
		case value == "" || len(value) > 128:
			return nil, status.Errorf(codes.InvalidArgument, "%s must have 1 to 128 characters", field)
		case strings.Contains(value, "@"):
			return nil, status.Errorf(codes.InvalidArgument, "%s is kept after the erasure and must not contain an e-mail address", field)
		}
	}
	queries := commodoredb.New(s.dbFor(ctx))
	existing, err := accountErasure(ctx, queries, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read the erasure request: %v", err)
	}
	if existing != nil {
		if existing.GetReference() != reference {
			return nil, status.Errorf(codes.AlreadyExists, "the account already has an erasure request with reference %s", existing.GetReference())
		}
		if !req.GetAgain() {
			if len(req.GetSettlements()) == 0 {
				return existing, nil
			}
			if err = s.settleRecordedErasure(ctx, tenantID, req.GetSettlements()); err != nil {
				return nil, err
			}
			return accountErasure(ctx, queries, tenantID)
		}
	}
	if req.GetTenantName() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_name is required")
	}
	account, err := queries.GetTenantAccountClosureState(ctx, tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "read the account state: %v", err)
	}
	if !account.ClosedAt.Valid {
		return nil, status.Error(codes.FailedPrecondition, "the account is not closed; close it with: frameworks admin tenants deactivate")
	}
	if !account.QuartermasterClosedAt.Valid {
		return nil, status.Error(codes.FailedPrecondition, "Quartermaster has not confirmed that the account is closed")
	}
	if s.authorityTenantSource == nil {
		return nil, status.Error(codes.Unavailable, "Quartermaster must confirm the tenant before the erasure")
	}
	tenant, err := s.authorityTenantSource.GetTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if tenant.GetTenant().GetId() != tenantID || tenant.GetTenant().GetName() != req.GetTenantName() {
		return nil, status.Error(codes.FailedPrecondition, "tenant name confirmation does not match Quartermaster")
	}
	blockers, err := s.tenantErasureBlockers(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	settled, err := settleErasure(req.GetSettlements(), blockers[erasureStepCommodore], nil, nil, middleware.GetUserID(ctx), time.Now())
	if err != nil {
		return nil, err
	}
	blockers[erasureStepCommodore] = openErasureBlockers(blockers[erasureStepCommodore], settled)
	if left := describeErasureBlockers(blockers); left != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "the account cannot be erased: %s", left)
	}
	if existing != nil {
		if err = s.repeatErasure(ctx, tenantID, settled); err != nil {
			return nil, err
		}
		return accountErasure(ctx, queries, tenantID)
	}
	settledBlockers, err := json.Marshal(settled)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "store the settled blockers: %v", err)
	}
	steps, err := tenantErasureSteps()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read erasure rules: %v", err)
	}
	cells, err := s.tenantMediaCells(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "list every media cell of the account: %v", err)
	}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		created, createErr := q.CreateAccountErasure(ctx, commodoredb.CreateAccountErasureParams{
			TenantID: tenantID, Reference: reference, VerificationMethod: verification, RequestedBy: middleware.GetUserID(ctx), MediaCells: cells, SettledBlockers: settledBlockers,
		})
		if createErr != nil {
			return createErr
		}
		if created == 0 {
			return status.Error(codes.Aborted, "another erasure request for the account was recorded meanwhile")
		}
		for _, step := range steps {
			if createErr = q.AddAccountErasureService(ctx, commodoredb.AddAccountErasureServiceParams{TenantID: tenantID, Service: step.name, Stage: step.stage}); createErr != nil {
				return createErr
			}
		}
		return q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
			TenantID: tenantID, ActorUserID: middleware.GetUserID(ctx), TargetID: tenantID, Action: "erasure_requested",
			Reason: fmt.Sprintf("reference %s; verified by %s", reference, verification),
		})
	})
	if err != nil {
		return nil, err
	}
	return accountErasure(ctx, queries, tenantID)
}

// runTenantErasures continues the recorded erasures until shutdown.
func (s *CommodoreServer) runTenantErasures(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		s.continueTenantErasuresOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type tenantErasureClaim struct {
	commodoredb.ClaimAccountErasureServiceRow
	// recheck asks a service of a completed request once more.
	recheck bool
}

// claimTenantErasure claims a step of an open request, or else a completed one
// that kept rows until a date which has passed, or else, when rechecks is set, one
// that is due to be asked once more.
func (s *CommodoreServer) claimTenantErasure(ctx context.Context, rechecks bool) (*tenantErasureClaim, error) {
	queries := commodoredb.New(s.dbFor(ctx))
	open, err := queries.ClaimAccountErasureService(ctx, commodoredb.ClaimAccountErasureServiceParams{RecountStage: erasureStageRecount, FenceSeconds: tenantErasureFence.Seconds()})
	if err != nil {
		return nil, err
	}
	if len(open) > 0 {
		return &tenantErasureClaim{ClaimAccountErasureServiceRow: open[0]}, nil
	}
	kept, err := queries.ClaimKeptErasureRows(ctx)
	if err != nil {
		return nil, err
	}
	if len(kept) > 0 {
		return &tenantErasureClaim{ClaimAccountErasureServiceRow: commodoredb.ClaimAccountErasureServiceRow(kept[0])}, nil
	}
	if !rechecks {
		return nil, nil
	}
	due, err := queries.ClaimErasureRecheck(ctx)
	if err != nil || len(due) == 0 {
		return nil, err
	}
	return &tenantErasureClaim{ClaimAccountErasureServiceRow: commodoredb.ClaimAccountErasureServiceRow(due[0]), recheck: true}, nil
}

// continueTenantErasuresOnce calls every service that is due, each through its
// own claim, so a failing one holds up neither the others nor other accounts.
func (s *CommodoreServer) continueTenantErasuresOnce(ctx context.Context) {
	rechecks := 0
	for range tenantErasureCalls {
		claimed, err := s.claimTenantErasure(ctx, rechecks < tenantRecheckCalls)
		if err != nil {
			s.logger.WithError(err).Warn("Claim tenant erasures")
			break
		}
		if claimed == nil {
			break
		}
		claim := *claimed
		if claim.recheck {
			rechecks++
		}
		callCtx, cancel := context.WithTimeout(ctx, tenantErasureLease)
		result, callErr := s.eraseTenantStep(callCtx, claim)
		cancel()
		if err = s.recordTenantErasure(ctx, claim, result, callErr); err != nil {
			s.logger.WithError(err).WithField("tenant_id", claim.TenantID).WithField("service", claim.Service).Warn("Record tenant erasure")
			break
		}
	}
	s.reportTenantErasures(ctx)
}

// eraseTenantStep carries out one call of one step, unless something stands
// against the erasure by now.
func (s *CommodoreServer) eraseTenantStep(ctx context.Context, claim tenantErasureClaim) (*erasurepb.EraseTenantDataResponse, error) {
	blockers, err := s.erasureBlockers(ctx, claim.TenantID)
	if err != nil {
		return nil, fmt.Errorf("check what blocks the erasure: %w", err)
	}
	if len(blockers) > 0 {
		return &erasurepb.EraseTenantDataResponse{TenantId: claim.TenantID, WaitingFor: blockers}, nil
	}
	switch claim.Service {
	case erasureStepCommodore:
		return s.tenantErasure(s.dbFor(ctx)).Erase(ctx, erasure.Request{ID: claim.RequestID, TenantID: claim.TenantID, ResumeAt: claim.ResumeAt})
	case erasureStepRecount:
		return s.recountTenantErasure(ctx, claim)
	case erasureStepMedia:
		return s.eraseTenantMediaStep(ctx, claim)
	}
	if erase := s.outsideErasers[claim.Service]; erase != nil {
		return s.eraseTenantOutside(ctx, claim, erase)
	}
	if eraser := s.erasers[claim.Service]; eraser != nil {
		return eraser.EraseTenantData(ctx, claim.RequestID, claim.TenantID, claim.ResumeAt)
	}
	return s.eraseWithoutService(ctx, claim)
}

// recountTenantErasure asks every completed service once more, because an event
// or a refresh can bring rows back after a service finished. A service that
// still found something starts again, and so does the recount after it.
func (s *CommodoreServer) recountTenantErasure(ctx context.Context, claim tenantErasureClaim) (*erasurepb.EraseTenantDataResponse, error) {
	queries := commodoredb.New(s.dbFor(ctx))
	services, err := queries.ListAccountErasureServices(ctx, claim.TenantID)
	if err != nil {
		return nil, err
	}
	services = slices.DeleteFunc(services, func(service commodoredb.ListAccountErasureServicesRow) bool {
		return service.Stage >= erasureStageRecount
	})
	results, failures := make([]*erasurepb.EraseTenantDataResponse, len(services)), make([]error, len(services))
	var calls sync.WaitGroup
	for i, service := range services {
		calls.Go(func() {
			callCtx, cancel := context.WithTimeout(ctx, tenantRecountCall)
			defer cancel()
			var callErr error
			if results[i], callErr = s.eraseTenantStep(callCtx, tenantErasureClaim{ClaimAccountErasureServiceRow: commodoredb.ClaimAccountErasureServiceRow{
				TenantID: claim.TenantID, RequestID: claim.RequestID, RequestedBy: claim.RequestedBy, Service: service.Service, CellID: service.CellID,
			}}); callErr != nil {
				failures[i] = fmt.Errorf("%s: %w", service.Service, callErr)
			}
		})
	}
	calls.Wait()
	none := int64(0)
	out := &erasurepb.EraseTenantDataResponse{TenantId: claim.TenantID, Done: true, RowsRemaining: &none}
	for i, result := range results {
		if failures[i] != nil || result.GetDone() && result.GetRowsDeleted() == 0 && result.GetRowsAnonymised() == 0 {
			continue
		}
		out.Done, out.RowsRemaining = false, nil
		if err = queries.ReopenAccountErasureService(ctx, commodoredb.ReopenAccountErasureServiceParams{
			TenantID: claim.TenantID, Service: services[i].Service, RowsDeleted: result.GetRowsDeleted(), RowsAnonymised: result.GetRowsAnonymised(),
		}); err != nil {
			return nil, err
		}
	}
	if err = errors.Join(failures...); err != nil {
		return nil, err
	}
	return out, nil
}

// recordTenantErasure stores the answer of one call. A service that has rows
// left, changed none and got no further cannot finish by itself, so that counts
// as a failure.
func (s *CommodoreServer) recordTenantErasure(ctx context.Context, claim tenantErasureClaim, result *erasurepb.EraseTenantDataResponse, callErr error) error {
	queries := commodoredb.New(s.dbFor(ctx))
	remaining := sql.NullInt64{}
	if result != nil && result.RowsRemaining != nil {
		remaining = sql.NullInt64{Int64: result.GetRowsRemaining(), Valid: true}
	}
	failure := ""
	switch {
	case callErr != nil:
		failure = callErr.Error()
	case result.GetDone() || len(result.GetWaitingFor()) > 0 || result.GetRowsDeleted()+result.GetRowsAnonymised() > 0:
	case result.GetRowsRemaining() > 0:
		failure = "rows that cannot be erased: " + remainingTables(result)
	case claim.Service != erasureStepRecount && !remaining.Valid && result.GetResumeAt() == claim.ResumeAt:
		failure = "nothing was erased within the time limit"
		if claim.ResumeAt != "" {
			failure += ", at " + claim.ResumeAt
		}
	}
	if failure != "" {
		s.logger.WithField("tenant_id", claim.TenantID).WithField("service", claim.Service).WithField("error", failure).Warn("Erase tenant data")
		return queries.RecordAccountErasureFailure(ctx, commodoredb.RecordAccountErasureFailureParams{
			TenantID: claim.TenantID, Service: claim.Service, CellID: claim.CellID, AttemptedAt: claim.AttemptedAt, Failure: failure, RowsRemaining: remaining,
		})
	}
	var waiting []string
	for _, reason := range result.GetWaitingFor() {
		waiting = append(waiting, fmt.Sprintf("%s (%s)", reason.GetDetail(), reason.GetCode()))
	}
	keptUntil := sql.NullTime{}
	if result.GetKeptUntil() != nil {
		keptUntil = sql.NullTime{Time: result.GetKeptUntil().AsTime(), Valid: true}
	}
	keptNext := sql.NullTime{}
	if result.GetKeptNext() != nil {
		keptNext = sql.NullTime{Time: result.GetKeptNext().AsTime(), Valid: true}
	}
	if rows := result.GetRowsDeleted() + result.GetRowsAnonymised(); claim.recheck && rows > 0 {
		s.logger.WithField("tenant_id", claim.TenantID).WithField("service", claim.Service).WithField("rows", rows).Warn("Found and erased data that was stored after the account was erased")
	}
	recorded, err := queries.RecordAccountErasureResult(ctx, commodoredb.RecordAccountErasureResultParams{
		TenantID: claim.TenantID, Service: claim.Service, CellID: claim.CellID, AttemptedAt: claim.AttemptedAt,
		Done: result.GetDone(), WaitingFor: strings.Join(waiting, "; "), RowsDeleted: result.GetRowsDeleted(), RowsAnonymised: result.GetRowsAnonymised(),
		RowsRemaining: remaining, RowsKept: result.GetRowsKept(), KeptUntil: keptUntil, Unconfirmed: strings.Join(result.GetUnconfirmed(), "; "),
		KeptOutside: strings.Join(result.GetKeptOutside(), "; "), NotApplicable: result.GetNotApplicable(),
		NeedsConfirmation: result.GetNeedsConfirmation(), ResumeAt: result.GetResumeAt(), KeptNext: keptNext,
		Recheck: claim.recheck, RecheckSeconds: tenantErasureRecheck.Seconds(),
	})
	if err != nil || recorded == 0 || !result.GetDone() {
		return err
	}
	if _, err = queries.FenceAccountErasure(ctx, commodoredb.FenceAccountErasureParams{TenantID: claim.TenantID, RecountStage: erasureStageRecount}); err != nil {
		return err
	}
	completed, err := queries.CompleteAccountErasure(ctx, completeErasureParams(claim.TenantID))
	if err == nil && completed > 0 {
		s.logger.WithField("tenant_id", claim.TenantID).Info("Tenant erasure completed")
	}
	return err
}

func completeErasureParams(tenantID string) commodoredb.CompleteAccountErasureParams {
	return commodoredb.CompleteAccountErasureParams{TenantID: tenantID, RecheckSeconds: tenantErasureRecheck.Seconds(), Rechecked: erasuresRechecked}
}

func remainingTables(result *erasurepb.EraseTenantDataResponse) string {
	var tables []string
	for _, table := range result.GetRemaining() {
		tables = append(tables, fmt.Sprintf("%s %d", table.GetTable(), table.GetDeletedRows()+table.GetAnonymisedRows()))
	}
	slices.Sort(tables)
	return strings.Join(tables, ", ")
}

func (s *CommodoreServer) reportTenantErasures(ctx context.Context) {
	if s.metrics == nil || s.metrics.TenantErasuresOpen == nil {
		return
	}
	counts, err := commodoredb.New(s.dbFor(ctx)).CountOpenAccountErasures(ctx)
	if err != nil {
		s.metrics.TenantErasureReadFailures.WithLabelValues().Inc()
		s.logger.WithError(err).Warn("Could not count open tenant erasures; retaining last successful count")
		return
	}
	s.metrics.TenantErasuresOpen.WithLabelValues().Set(float64(counts.Open))
	s.metrics.TenantErasuresStalled.WithLabelValues().Set(float64(counts.Stalled))
}

func accountErasureService(service commodoredb.ListAccountErasureServicesRow) *commodorepb.AccountErasureService {
	out := &commodorepb.AccountErasureService{
		Service: service.Service, CellId: service.CellID, Stage: int32(service.Stage), State: service.State,
		RowsDeleted: service.RowsDeleted, RowsAnonymised: service.RowsAnonymised, RowsKept: service.RowsKept,
		KeptUntil: optionalTimestamp(service.KeptUntil), Failures: service.Failures, LastError: service.LastError,
		WaitingFor: service.WaitingFor, Unconfirmed: service.Unconfirmed, KeptOutside: service.KeptOutside, NotApplicable: service.NotApplicable, NeedsConfirmation: service.NeedsConfirmation, KeptNext: optionalTimestamp(service.KeptNext),
		AttemptedAt: optionalTimestamp(service.AttemptedAt), CompletedAt: optionalTimestamp(service.CompletedAt),
	}
	if service.RowsRemaining.Valid {
		out.RowsRemaining = &service.RowsRemaining.Int64
	}
	return out
}
