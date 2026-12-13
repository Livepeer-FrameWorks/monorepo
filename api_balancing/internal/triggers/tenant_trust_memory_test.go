package triggers

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/url"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/control"

	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// memoryTrust is a TenantTrustMemory held in a map, standing in for the
// table that survives a restart.
type memoryTrust struct {
	mu     sync.Mutex
	levels map[string]bool
	writes int
}

func (m *memoryTrust) RememberTenantTrust(_ context.Context, tenantID string, unverified bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.levels == nil {
		m.levels = map[string]bool{}
	}
	m.levels[tenantID] = unverified
	m.writes++
	return nil
}

func (m *memoryTrust) RecallTenantTrust(_ context.Context, tenantID string) (bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	unverified, known := m.levels[tenantID]
	return unverified, known, nil
}

// rememberVerifiedForTest records that a billing read once answered the
// tenant verified, as viewer admission tests without a billing authority need.
func rememberVerifiedForTest(p *Processor, tenantID string) {
	p.knownTrust.Store(tenantID, false)
}

// switchableAdmission answers ValidateTenant with a fixed response, or fails
// like an unreachable billing authority once down is set.
type switchableAdmission struct {
	trustTenantAdmission
	down bool
}

func (a *switchableAdmission) ValidateTenant(ctx context.Context, tenantID, userID string) (*quartermasterpb.ValidateTenantResponse, error) {
	if a.down {
		return &quartermasterpb.ValidateTenantResponse{BillingStatusUnavailable: true}, nil
	}
	return a.trustTenantAdmission.ValidateTenant(ctx, tenantID, userID)
}

func userNewWithoutBilling(t *testing.T, p *Processor, tenantID, query string) string {
	t.Helper()
	admitViewerPlacementForTest(t, p)
	const internal = "trust-stream"
	// The stream context carries no billing answer, so admission has to ask
	// the billing authority, which is down.
	p.streamCache.Set(streamContextCacheKey("live+"+internal), streamContext{
		TenantID: tenantID, OriginClusterID: "cluster-origin", RequiresAuthKnown: true,
	}, time.Minute)
	resp, abort, err := p.handleUserNew(&ipcpb.MistTrigger{
		NodeId: "node-trust", ClusterId: ptrTrigHandlers("test-cluster"), TenantId: ptrTrigHandlers(tenantID),
		TriggerPayload: &ipcpb.MistTrigger_ViewerConnect{ViewerConnect: &ipcpb.ViewerConnectTrigger{
			StreamName: "live+" + internal, Connector: "RTMP", SessionId: "sess-" + t.Name(),
			RequestUrl: "rtmp://edge.example/play/" + internal + query,
		}},
	})
	if err != nil || abort {
		t.Fatalf("USER_NEW abort=%v err=%v", abort, err)
	}
	return resp
}

// With billing unreachable and no trust level ever observed for the tenant,
// USER_NEW holds its stream to owner preview instead of admitting the public.
func TestUserNewWithoutBillingOrKnownTrustHoldsToOwnerPreview(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control.SetOwnerPreviewTrust(sharedauthority.TrustSet{"key-1": public})
	t.Cleanup(func() { control.SetOwnerPreviewTrust(nil) })
	owner, err := sharedauthority.SignOwnerPreview(private, "key-1", "tenant-new", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, query, want string }{
		{"public viewer", "", "false"},
		{"owner preview", "?" + mist.OwnerPreviewParam + "=" + url.QueryEscape(owner), "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStateTrigHandlers(t)
			p := minimalProcessorTrigHandlers(t)
			p.tenantAdmission = &switchableAdmission{down: true}
			p.SetTenantTrustMemory(&memoryTrust{})
			if got := userNewWithoutBilling(t, p, "tenant-new", tc.query); got != tc.want {
				t.Fatalf("USER_NEW = %q, want %q", got, tc.want)
			}
		})
	}
}

// A tenant observed verified keeps public playback through a billing outage
// that starts after a Foghorn restart: the level survives in the memory.
func TestUserNewWithoutBillingUsesRememberedTrustAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unverified bool
		want       string
	}{
		{"verified", false, "true"},
		{"unverified", true, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := &memoryTrust{}
			before := minimalProcessorTrigHandlers(t)
			before.SetTenantTrustMemory(memory)
			before.tenantAdmission = &switchableAdmission{trustTenantAdmission: trustTenantAdmission{response: &quartermasterpb.ValidateTenantResponse{
				Valid: true, IsActive: true, BillingModel: "postpaid", AccountUnverified: tc.unverified,
			}}}
			if status := before.GetBillingStatus(context.Background(), "", "tenant-known"); status.State == BillingStatusUnavailable {
				t.Fatalf("billing read before the outage = %+v", status)
			}

			resetStateTrigHandlers(t)
			restarted := minimalProcessorTrigHandlers(t)
			restarted.SetTenantTrustMemory(memory)
			restarted.tenantAdmission = &switchableAdmission{down: true}
			if got := userNewWithoutBilling(t, restarted, "tenant-known", ""); got != tc.want {
				t.Fatalf("USER_NEW after restart = %q, want %q", got, tc.want)
			}
		})
	}
}

// Repeated billing reads with an unchanged trust level write the memory once.
func TestRememberedTrustWritesOnlyChanges(t *testing.T) {
	memory := &memoryTrust{}
	admission := &switchableAdmission{trustTenantAdmission: trustTenantAdmission{response: &quartermasterpb.ValidateTenantResponse{
		Valid: true, IsActive: true, BillingModel: "postpaid",
	}}}
	p := minimalProcessorTrigHandlers(t)
	p.SetTenantTrustMemory(memory)
	p.tenantAdmission = admission
	for range 3 {
		p.InvalidateTenantCache("tenant-a")
		p.GetBillingStatus(context.Background(), "", "tenant-a")
	}
	if memory.writes != 1 {
		t.Fatalf("memory writes = %d, want 1", memory.writes)
	}
}

// The abuse evaluator still reports a tenant whose billing cannot be read as
// unknown, never as unverified, even though admission holds it.
func TestTenantVerificationUnknownWithoutBilling(t *testing.T) {
	p := minimalProcessorTrigHandlers(t)
	p.SetTenantTrustMemory(&memoryTrust{})
	p.tenantAdmission = &switchableAdmission{down: true}
	if got := p.TenantVerification(context.Background(), "tenant-new"); got != abuse.VerificationUnknown {
		t.Fatalf("verification = %v, want unknown", got)
	}
}
