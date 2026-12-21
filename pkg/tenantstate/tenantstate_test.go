package tenantstate

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeReader struct {
	mu        sync.Mutex
	suspended map[string]bool
	err       error
	calls     atomic.Int32
	sawTenant string
}

func (f *fakeReader) set(tenant string, suspended bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended[tenant], f.err = suspended, err
}

func (f *fakeReader) ValidateTenant(ctx context.Context, tenantID, _ string) (*quartermasterpb.ValidateTenantResponse, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sawTenant = ctxkeys.GetTenantID(ctx)
	if f.err != nil {
		return nil, f.err
	}
	s := f.suspended[tenantID]
	return &quartermasterpb.ValidateTenantResponse{Valid: !s, IsActive: !s, OperatorSuspended: s}, nil
}

func newFake() *fakeReader { return &fakeReader{suspended: map[string]bool{}} }

func TestRequireFollowsSuspensionWithinFreshWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		g := New(f)
		if err := g.Require(t.Context(), "a"); err != nil {
			t.Fatalf("active tenant refused: %v", err)
		}
		f.set("a", true, nil)
		time.Sleep(freshFor + time.Millisecond)
		if err := g.Require(t.Context(), "a"); !grpcutil.IsAccountSuspended(err) {
			t.Fatalf("suspended tenant = %v, want ACCOUNT_SUSPENDED", err)
		}
		if err := g.Require(t.Context(), "b"); err != nil {
			t.Fatalf("other tenant refused: %v", err)
		}
	})
}

func TestUnreadableStateFailsClosedForPrivilegedAndKeepsKnownTenantsWorking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		g := New(f)
		if err := g.Require(t.Context(), "known"); err != nil {
			t.Fatal(err)
		}
		f.set("known", false, errors.New("down"))
		time.Sleep(freshFor + time.Millisecond)
		if err := g.Require(t.Context(), "known"); status.Code(err) != codes.Unavailable {
			t.Fatalf("privileged operation during outage = %v, want Unavailable", err)
		}
		if s, err := g.SuspendedLastKnown(t.Context(), "known"); err != nil || s {
			t.Fatalf("known tenant during outage = %v, %v; want active", s, err)
		}
		if _, err := g.SuspendedLastKnown(t.Context(), "cold"); !errors.Is(err, ErrUnknown) {
			t.Fatalf("never-read tenant = %v, want ErrUnknown", err)
		}
		time.Sleep(lastKnownFor)
		if _, err := g.SuspendedLastKnown(t.Context(), "known"); !errors.Is(err, ErrUnknown) {
			t.Fatalf("expired last answer = %v, want ErrUnknown", err)
		}
		f.set("known", false, nil)
		time.Sleep(failureFor + time.Millisecond)
		if err := g.Require(t.Context(), "known"); err != nil {
			t.Fatalf("after recovery: %v", err)
		}
	})
}

func TestReadsAreSharedAndCarryNoCallerIdentity(t *testing.T) {
	f := newFake()
	g := New(f)
	ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, "caller")
	for range 50 {
		if err := g.Require(ctx, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("reads = %d, want 1", n)
	}
	if f.sawTenant != "" {
		t.Fatalf("shared read carried caller tenant %q", f.sawTenant)
	}
}

func TestNilGuardRefuses(t *testing.T) {
	var g *Guard
	if err := g.Require(t.Context(), "a"); status.Code(err) != codes.Unavailable {
		t.Fatalf("nil guard = %v, want Unavailable", err)
	}
}
