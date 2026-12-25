package abuse

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Refusal reasons that count as abuse signals. ReasonAccountSuspended is the
// public ingest error code Foghorn refuses a suspended account with; any
// refusal reason containing "block" is a blocklist refusal.
const (
	ReasonAccountSuspended = "account_suspended"
	// ReasonBlocklistedTarget names a push target, pull source or import
	// source refused because its host is blocklisted.
	ReasonBlocklistedTarget = "blocklisted_target"
)

var refusalMetrics atomic.Pointer[Metrics]

// SetRefusalMetrics installs the counters the refusal hooks write.
func SetRefusalMetrics(m *Metrics) { refusalMetrics.Store(m) }

// IsAbuseRefusal reports whether a refusal reason is an abuse signal.
func IsAbuseRefusal(reason string) bool {
	reason = strings.ToLower(strings.TrimSpace(reason))
	return reason == ReasonAccountSuspended || strings.Contains(reason, "block")
}

// RecordPublishRefusal counts a refused publish whose reason is an abuse
// signal. tenantID is the tenant a validated stream key named, or empty for a
// publisher refused before its key resolved (a blocklisted address).
func RecordPublishRefusal(reason, tenantID string) {
	reason = strings.ToLower(strings.TrimSpace(reason))
	if !IsAbuseRefusal(reason) {
		return
	}
	m := refusalMetrics.Load()
	if m == nil || m.PublishRefusals == nil {
		return
	}
	m.PublishRefusals.WithLabelValues(strings.TrimSpace(tenantID), reason).Inc()
}

// RecordBlocklistRefusal counts a push target, pull source or import source
// Foghorn refused to start, or a viewer it refused, because a host it names is blocklisted.
func RecordBlocklistRefusal(tenantID string) {
	RecordPublishRefusal(ReasonBlocklistedTarget, tenantID)
}

// TenantGetter is the Quartermaster call the tenant directory uses.
type TenantGetter interface {
	GetTenant(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error)
}

// QuartermasterTenants answers tenant age from Quartermaster.
type QuartermasterTenants struct{ Client TenantGetter }

// TenantCreatedAt returns the tenant's creation time.
func (q QuartermasterTenants) TenantCreatedAt(ctx context.Context, tenantID string) (time.Time, error) {
	if q.Client == nil {
		return time.Time{}, errors.New("quartermaster unavailable")
	}
	resp, err := q.Client.GetTenant(ctx, tenantID)
	if err != nil {
		return time.Time{}, err
	}
	if msg := resp.GetError(); msg != "" {
		return time.Time{}, errors.New(msg)
	}
	created := resp.GetTenant().GetCreatedAt()
	if created == nil {
		return time.Time{}, errors.New("tenant has no creation time")
	}
	return created.AsTime(), nil
}

// UnknownVerification answers VerificationUnknown for every tenant.
type UnknownVerification struct{}

// TenantVerification returns VerificationUnknown.
func (UnknownVerification) TenantVerification(context.Context, string) Verification {
	return VerificationUnknown
}

// DeferredVerification forwards to a verification directory bound after the
// evaluator starts, answering VerificationUnknown until then.
type DeferredVerification struct {
	directory atomic.Pointer[VerificationDirectory]
}

// Bind sets the directory later lookups use.
func (d *DeferredVerification) Bind(directory VerificationDirectory) {
	if directory == nil {
		return
	}
	d.directory.Store(&directory)
}

// TenantVerification answers from the bound directory.
func (d *DeferredVerification) TenantVerification(ctx context.Context, tenantID string) Verification {
	directory := d.directory.Load()
	if directory == nil {
		return VerificationUnknown
	}
	return (*directory).TenantVerification(ctx, tenantID)
}
