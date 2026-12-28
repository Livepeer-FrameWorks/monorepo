// Package verification owns a tenant's trust level: unverified tenants ingest
// and preview their own streams, and verified tenants get public playback,
// restreaming, pull sources and the full free tier.
//
// A tenant is verified by a card saved through Stripe card verification, by
// any successful payment or paid tier (recorded by database triggers in the
// transaction that writes the payment), or by an operator. One card verifies
// at most one free account.
package verification

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	platformblocklist "github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// Refusal reasons of a card verification that did not verify the tenant.
const (
	RefusalDuplicateCard   = "duplicate_card"
	RefusalOperatorHold    = "operator_hold"
	RefusalCardUnavailable = "card_unavailable"
	// RefusalBlockedCard is a card on the platform blocklist. It is recorded
	// only in the operator audit; the tenant sees RefusalCardUnavailable.
	RefusalBlockedCard = "blocked_card"
)

// PublicRefusal is the refusal a tenant is shown. A blocklisted card reads as
// a card that could not be used, so the tenant never learns it is blocked.
func PublicRefusal(refusal string) string {
	if refusal == RefusalBlockedCard {
		return RefusalCardUnavailable
	}
	return refusal
}

// Verification methods.
const (
	MethodCard     = "card"
	MethodPayment  = "payment"
	MethodPaidTier = "paid_tier"
	MethodOperator = "operator"
)

// Actor kinds recorded in the audit.
const (
	ActorSystem   = "system"
	ActorTenant   = "tenant"
	ActorOperator = "operator"
)

// FingerprintChecker decides whether a card may verify a tenant. It returns
// a refusal reason, or "" when the card may verify it. Checkers compose: the
// duplicate-card rule and an operator card blocklist each implement it.
type FingerprintChecker interface {
	CardRefusal(ctx context.Context, q purserdb.DBTX, tenantID, fingerprint string) (string, error)
}

// Checkers applies each checker in order; the first refusal wins.
type Checkers []FingerprintChecker

// CardRefusal implements FingerprintChecker.
func (c Checkers) CardRefusal(ctx context.Context, q purserdb.DBTX, tenantID, fingerprint string) (string, error) {
	for _, checker := range c {
		if checker == nil {
			continue
		}
		refusal, err := checker.CardRefusal(ctx, q, tenantID, fingerprint)
		if err != nil || refusal != "" {
			return refusal, err
		}
	}
	return "", nil
}

// DuplicateCardChecker refuses a card whose fingerprint already verifies
// another tenant, unless that tenant is active and has evidence of its own
// (purser.tenant_verification_evidence).
type DuplicateCardChecker struct{}

// CardRefusal implements FingerprintChecker.
func (DuplicateCardChecker) CardRefusal(ctx context.Context, q purserdb.DBTX, tenantID, fingerprint string) (string, error) {
	blocked, err := purserdb.New(q).CardFingerprintVerifiesAnotherFreeTenant(ctx, purserdb.CardFingerprintVerifiesAnotherFreeTenantParams{
		CardFingerprint: sql.NullString{String: fingerprint, Valid: true}, TenantID: tenantID,
	})
	if err != nil {
		return "", fmt.Errorf("check card fingerprint: %w", err)
	}
	if blocked {
		return RefusalDuplicateCard, nil
	}
	return "", nil
}

// Blocklist answers whether a value is on the platform blocklist. Commodore's
// client implements it.
type Blocklist interface {
	IsBlocked(ctx context.Context, entryType, value string) (bool, string, error)
}

// BlocklistChecker refuses a card whose fingerprint is on the platform
// blocklist. Without a blocklist, or when it cannot be asked, it fails: the
// card does not verify the tenant and the attempt is retried.
type BlocklistChecker struct {
	Blocklist Blocklist
}

// CardRefusal implements FingerprintChecker.
func (c BlocklistChecker) CardRefusal(ctx context.Context, _ purserdb.DBTX, _, fingerprint string) (string, error) {
	if c.Blocklist == nil {
		return "", errors.New("card blocklist is not configured")
	}
	blocked, _, err := c.Blocklist.IsBlocked(ctx, string(platformblocklist.CardFingerprint), fingerprint)
	if err != nil {
		return "", fmt.Errorf("check card blocklist: %w", err)
	}
	if blocked {
		return RefusalBlockedCard, nil
	}
	return "", nil
}

// Card is the card a completed Stripe card verification saved.
type Card struct {
	Fingerprint   string
	Brand         string
	Last4         string
	SetupIntentID string
}

// Outcome is the result of a verification attempt.
type Outcome struct {
	// Verified is true when the tenant is verified after the attempt,
	// including a tenant that already was.
	Verified bool
	// Changed is true when the attempt changed the trust level.
	Changed bool
	// Refusal names why a card attempt did not verify the tenant.
	Refusal string
}

// State is a tenant's trust level as the API reports it.
type State struct {
	TenantID      string
	Verified      bool
	Method        string
	VerifiedAt    time.Time
	CardBrand     string
	CardLast4     string
	OperatorHold  bool
	LastRefusal   string
	LastRefusalAt time.Time
	History       []Event
}

// Event is one audit row.
type Event struct {
	Outcome   string
	Method    string
	ActorKind string
	ActorID   string
	Reason    string
	CreatedAt time.Time
}

// Service reads and changes tenant trust levels.
type Service struct {
	DB *sql.DB
	// Cards is the platform card blocklist, asked before a verification takes
	// its locks.
	Cards Blocklist
	// Checker reads this database under those locks.
	Checker FingerprintChecker
}

// New returns a Service applying the duplicate-card rule and the platform
// card blocklist. Further checkers run after the duplicate-card rule.
func New(db *sql.DB, cards Blocklist, extra ...FingerprintChecker) *Service {
	checkers := append(Checkers{DuplicateCardChecker{}}, extra...)
	return &Service{DB: db, Cards: cards, Checker: checkers}
}

// Get returns the tenant's trust level. A tenant without a row reads the
// trust level its payment evidence gives it, as the billing reads do.
func (s *Service) Get(ctx context.Context, tenantID string, includeHistory bool) (State, error) {
	state := State{TenantID: tenantID}
	queries := purserdb.New(s.DB)
	row, err := queries.GetTenantVerification(ctx, tenantID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		method, evidenceErr := queries.GetTenantVerificationEvidence(ctx, tenantID)
		if evidenceErr != nil {
			return State{}, fmt.Errorf("read tenant payment evidence: %w", evidenceErr)
		}
		state.Verified, state.Method = method != "", method
	case err != nil:
		return State{}, fmt.Errorf("read tenant verification: %w", err)
	default:
		state.Verified = row.Status == "verified"
		state.Method = row.Method
		if row.VerifiedAt.Valid {
			state.VerifiedAt = row.VerifiedAt.Time
		}
		state.CardBrand, state.CardLast4 = row.CardBrand, row.CardLast4
		state.OperatorHold = row.OperatorHold
		state.LastRefusal = row.LastRefusal
		if row.LastRefusalAt.Valid {
			state.LastRefusalAt = row.LastRefusalAt.Time
		}
	}
	if !includeHistory {
		return state, nil
	}
	events, err := queries.ListTenantVerificationEvents(ctx, purserdb.ListTenantVerificationEventsParams{TenantID: tenantID, RowLimit: 50})
	if err != nil {
		return State{}, fmt.Errorf("read tenant verification history: %w", err)
	}
	for _, event := range events {
		state.History = append(state.History, Event{
			Outcome: event.Outcome, Method: event.Method, ActorKind: event.ActorKind,
			ActorID: event.ActorID, Reason: event.Reason, CreatedAt: event.CreatedAt,
		})
	}
	return state, nil
}

// VerifyByCard records a completed Stripe card verification. A card that
// already verifies another free account, an operator hold, or a card without
// a fingerprint does not verify the tenant; the refusal is recorded so the
// verification page can explain it.
func (s *Service) VerifyByCard(ctx context.Context, tenantID string, card Card) (Outcome, error) {
	fingerprint := strings.TrimSpace(card.Fingerprint)
	// The blocklist is another service's. It is asked before the tenant and the
	// card are locked, and its answer, or that there is none, counts only for a
	// card that nothing else refuses.
	blocked, blocklistErr := "", error(nil)
	if fingerprint != "" {
		blocked, blocklistErr = BlocklistChecker{Blocklist: s.Cards}.CardRefusal(ctx, s.DB, tenantID, fingerprint)
	}
	var outcome Outcome
	err := fwdb.WithRetryablePostgresTx(ctx, s.DB, nil, func(tx *sql.Tx) error {
		outcome = Outcome{}
		queries := purserdb.New(tx)
		current, err := queries.LockTenantVerification(ctx, tenantID)
		if err != nil {
			return fmt.Errorf("lock tenant verification: %w", err)
		}
		if current.Status == "verified" {
			outcome.Verified = true
			return nil
		}
		refusal := ""
		switch {
		case current.OperatorHold:
			refusal = RefusalOperatorHold
		case fingerprint == "":
			refusal = RefusalCardUnavailable
		default:
			if lockErr := queries.LockCardFingerprintClaim(ctx, fingerprint); lockErr != nil {
				return fmt.Errorf("lock card fingerprint claim: %w", lockErr)
			}
			refusal, err = s.checker().CardRefusal(ctx, tx, tenantID, fingerprint)
			if err != nil {
				return err
			}
			if refusal == "" {
				if blocklistErr != nil {
					return blocklistErr
				}
				refusal = blocked
			}
		}
		if refusal != "" {
			outcome.Refusal = refusal
			if recordErr := queries.RecordTenantVerificationRefusal(ctx, purserdb.RecordTenantVerificationRefusalParams{
				Refusal: sql.NullString{String: PublicRefusal(refusal), Valid: true}, TenantID: tenantID,
			}); recordErr != nil {
				return fmt.Errorf("record card verification refusal: %w", recordErr)
			}
			return queries.InsertTenantVerificationEvent(ctx, purserdb.InsertTenantVerificationEventParams{
				TenantID: tenantID, Outcome: "refused", Method: MethodCard, ActorKind: ActorTenant,
				Reason: refusal, CardFingerprint: fingerprint,
			})
		}
		changed, err := queries.MarkTenantCardVerified(ctx, purserdb.MarkTenantCardVerifiedParams{
			CardFingerprint: sql.NullString{String: fingerprint, Valid: true}, CardBrand: card.Brand, CardLast4: card.Last4,
			SetupIntentID: sql.NullString{String: card.SetupIntentID, Valid: card.SetupIntentID != ""}, TenantID: tenantID,
		})
		if err != nil {
			return fmt.Errorf("mark tenant card verified: %w", err)
		}
		if changed == 0 {
			return nil
		}
		outcome.Verified, outcome.Changed = true, true
		if err := queries.InsertTenantVerificationEvent(ctx, purserdb.InsertTenantVerificationEventParams{
			TenantID: tenantID, Outcome: "verified", Method: MethodCard, ActorKind: ActorTenant,
			Reason: "card verification", CardFingerprint: fingerprint,
		}); err != nil {
			return err
		}
		return queries.EnqueueTenantVerificationRefresh(ctx, tenantID)
	})
	return outcome, err
}

// SetByOperator verifies or unverifies a tenant by hand. An unverify holds the
// tenant unverified until an operator verifies it again.
func (s *Service) SetByOperator(ctx context.Context, tenantID string, verified bool, actorID, reason string) (Outcome, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return Outcome{}, errors.New("a reason is required")
	}
	var outcome Outcome
	err := fwdb.WithRetryablePostgresTx(ctx, s.DB, nil, func(tx *sql.Tx) error {
		outcome = Outcome{Verified: verified}
		queries := purserdb.New(tx)
		if _, err := queries.LockTenantVerification(ctx, tenantID); err != nil {
			return fmt.Errorf("lock tenant verification: %w", err)
		}
		changed, err := queries.SetTenantVerificationByOperator(ctx, purserdb.SetTenantVerificationByOperatorParams{Verified: verified, TenantID: tenantID})
		if err != nil {
			return fmt.Errorf("set tenant verification: %w", err)
		}
		if changed == 0 {
			return nil
		}
		outcome.Changed = true
		eventOutcome := "unverified"
		if verified {
			eventOutcome = "verified"
		}
		if err := queries.InsertTenantVerificationEvent(ctx, purserdb.InsertTenantVerificationEventParams{
			TenantID: tenantID, Outcome: eventOutcome, Method: MethodOperator, ActorKind: ActorOperator,
			ActorID: actorID, Reason: reason,
		}); err != nil {
			return err
		}
		return queries.EnqueueTenantVerificationRefresh(ctx, tenantID)
	})
	return outcome, err
}

func (s *Service) checker() FingerprintChecker {
	if s.Checker == nil {
		return DuplicateCardChecker{}
	}
	return s.Checker
}
