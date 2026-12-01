package noderelay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeDNS gives the current answer and counts lookups.
type fakeDNS struct {
	mu     sync.Mutex
	answer []netip.Addr
	err    error
	calls  int
}

func (f *fakeDNS) set(err error, raw ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer, f.err = addrs(raw...), err
}

func (f *fakeDNS) lookup(context.Context, string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.answer, f.err
}

func (f *fakeDNS) requireCalls(t *testing.T, want int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != want {
		t.Fatalf("%d lookups, want %d", f.calls, want)
	}
}

func requireFinal(t *testing.T, d *DTSC, want string, wantErr error) {
	t.Helper()
	if want != "" {
		want = "dtsc://" + want + ":4200/a"
	}
	got, err := d.SourceURL(t.Context(), "dtsc://Edge.Example/a", DTSCOptions{})
	if got != want || !errors.Is(err, wantErr) {
		t.Fatalf("SourceURL = %q, %v, want %q, %v", got, err, want, wantErr)
	}
}

var errLookupFailed = errors.New("lookup failed")

func TestLookupIsCachedThenRefreshed(t *testing.T) {
	clock, dns := newFakeClock(), &fakeDNS{}
	d := newDTSC(dns.lookup, clock.Now)
	dns.set(nil, "93.184.216.34")
	requireFinal(t, d, "93.184.216.34", nil)
	dns.set(nil, "1.1.1.1")
	clock.Advance(answerLifetime - time.Nanosecond)
	requireFinal(t, d, "93.184.216.34", nil)
	dns.requireCalls(t, 1)
	clock.Advance(time.Nanosecond)
	requireFinal(t, d, "1.1.1.1", nil)
	dns.requireCalls(t, 2)
}

func TestFailedLookupReusesRecentAnswer(t *testing.T) {
	clock, dns := newFakeClock(), &fakeDNS{}
	d := newDTSC(dns.lookup, clock.Now)
	dns.set(nil, "93.184.216.34")
	requireFinal(t, d, "93.184.216.34", nil)

	dns.set(errLookupFailed)
	clock.Advance(answerLifetime)
	requireFinal(t, d, "93.184.216.34", nil)
	dns.requireCalls(t, 2)
	// A failure is not repeated for every request.
	requireFinal(t, d, "93.184.216.34", nil)
	dns.requireCalls(t, 2)

	clock.Advance(staleLifetime - answerLifetime)
	requireFinal(t, d, "93.184.216.34", nil)
	dns.requireCalls(t, 3)
	// The answer is too old now, also between two failed lookups.
	clock.Advance(time.Nanosecond)
	requireFinal(t, d, "", ErrUnavailable)
	dns.requireCalls(t, 3)
	clock.Advance(failureLifetime)
	requireFinal(t, d, "", ErrUnavailable)

	dns.set(nil, "1.1.1.1")
	clock.Advance(failureLifetime)
	requireFinal(t, d, "1.1.1.1", nil)
}

func TestWorkingLookupReplacesOlderPublicAnswer(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		answer  []string
		wantErr error
	}{
		{"only private addresses", nil, []string{"10.0.0.1", "fd00::1"}, ErrRefused},
		{"no addresses", nil, nil, ErrUnavailable},
		{"name does not exist", fmt.Errorf("lookup: %w", &net.DNSError{Err: "no such host", IsNotFound: true}), nil, ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock, dns := newFakeClock(), &fakeDNS{}
			d := newDTSC(dns.lookup, clock.Now)
			dns.set(nil, "93.184.216.34")
			requireFinal(t, d, "93.184.216.34", nil)

			dns.set(tc.err, tc.answer...)
			clock.Advance(answerLifetime)
			requireFinal(t, d, "", tc.wantErr)
			requireFinal(t, d, "", tc.wantErr)
			dns.requireCalls(t, 2)

			// A later failure may not bring the replaced answer back.
			dns.set(errLookupFailed)
			clock.Advance(answerLifetime)
			requireFinal(t, d, "", tc.wantErr)
			dns.requireCalls(t, 3)
		})
	}
}

func TestTemporaryNotFoundIsAFailedLookup(t *testing.T) {
	clock, dns := newFakeClock(), &fakeDNS{}
	d := newDTSC(dns.lookup, clock.Now)
	dns.set(nil, "93.184.216.34")
	requireFinal(t, d, "93.184.216.34", nil)
	dns.set(&net.DNSError{Err: "server misbehaving", IsNotFound: true, IsTemporary: true})
	clock.Advance(answerLifetime)
	requireFinal(t, d, "93.184.216.34", nil)
}

func TestCachedAnswersAreCheckedAgain(t *testing.T) {
	clock, dns := newFakeClock(), &fakeDNS{}
	d := newDTSC(dns.lookup, clock.Now)
	dns.set(nil, "93.184.216.34")
	requireFinal(t, d, "93.184.216.34", nil)
	_, denied, err := net.ParseCIDR("93.184.216.0/24")
	if err != nil {
		t.Fatal(err)
	}
	d.public.DeniedCIDRs = append(d.public.DeniedCIDRs, denied)
	requireFinal(t, d, "", ErrRefused)
	dns.set(errLookupFailed)
	clock.Advance(answerLifetime)
	requireFinal(t, d, "", ErrRefused)
}

func TestPublicAndPrivateUseOfOneAnswerStaySeparate(t *testing.T) {
	dns := &fakeDNS{}
	dns.set(nil, "10.0.0.1")
	d := newDTSC(dns.lookup, newFakeClock().Now)
	if got, err := d.SourceURL(t.Context(), "dtsc://edge.example/a", DTSCOptions{PrivateAllowed: true, Literal: true}); err != nil || got != "dtsc://10.0.0.1:4200/a" {
		t.Fatalf("private use = %q, %v", got, err)
	}
	requireFinal(t, d, "", ErrRefused)
	dns.requireCalls(t, 1)
}

func TestAnswersRotateWithinOneFamily(t *testing.T) {
	clock, dns := newFakeClock(), &fakeDNS{}
	d := newDTSC(dns.lookup, clock.Now)
	dns.set(nil, "2606:4700::1111", "9.9.9.9", "10.0.0.1", "1.1.1.1", "9.9.9.9")
	requireFinal(t, d, "1.1.1.1", nil)
	requireFinal(t, d, "9.9.9.9", nil)
	requireFinal(t, d, "1.1.1.1", nil)
	// A refresh that lists the addresses in another order continues the rotation.
	dns.set(nil, "1.1.1.1", "9.9.9.9")
	clock.Advance(answerLifetime)
	requireFinal(t, d, "9.9.9.9", nil)
	dns.set(nil, "2606:4700::2222", "2606:4700::1111")
	clock.Advance(answerLifetime)
	seen := map[string]bool{}
	for range 2 {
		got, err := d.SourceURL(t.Context(), "dtsc://edge.example/a", DTSCOptions{})
		if err != nil {
			t.Fatal(err)
		}
		seen[got] = true
	}
	if len(seen) != 2 {
		t.Fatalf("IPv6 answers did not rotate: %v", seen)
	}
}

// blockingDNS blocks every lookup until release is closed.
type blockingDNS struct {
	started chan string
	release chan struct{}
	running atomic.Int64
	most    atomic.Int64
}

func newBlockingDNS() *blockingDNS {
	return &blockingDNS{started: make(chan string, 1024), release: make(chan struct{})}
}

func (b *blockingDNS) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	running := b.running.Add(1)
	defer b.running.Add(-1)
	for {
		most := b.most.Load()
		if running <= most || b.most.CompareAndSwap(most, running) {
			break
		}
	}
	b.started <- host
	select {
	case <-b.release:
		return addrs("93.184.216.34"), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *blockingDNS) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-b.started:
	case <-time.After(testDeadline):
		t.Fatal("no lookup started")
	}
}

func TestCallerThatLeavesDoesNotCancelTheLookup(t *testing.T) {
	dns := newBlockingDNS()
	d := newDTSC(dns.lookup, time.Now)
	d.hosts.lookupTimeout, d.hosts.callerWait = time.Minute, time.Minute

	first, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() {
		_, err := d.SourceURL(first, "dtsc://edge.example/a", DTSCOptions{})
		left <- err
	}()
	dns.waitStarted(t)

	results := make(chan string, 8)
	for range cap(results) {
		go func() {
			got, err := d.SourceURL(t.Context(), "dtsc://EDGE.example/a", DTSCOptions{})
			results <- fmt.Sprint(got, " ", err)
		}()
	}
	cancel()
	if err := <-left; !errors.Is(err, context.Canceled) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled caller = %v", err)
	}
	close(dns.release)
	for range cap(results) {
		if got := <-results; got != "dtsc://93.184.216.34:4200/a <nil>" {
			t.Fatalf("remaining caller = %s", got)
		}
	}
	if extra := len(dns.started); extra != 0 {
		t.Fatalf("%d extra lookups", extra)
	}
}

func TestCancelledCallerStartsNoLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dns := newBlockingDNS()
	defer close(dns.release)
	d := newDTSC(dns.lookup, time.Now)
	if got, err := d.SourceURL(ctx, "dtsc://edge.example/a", DTSCOptions{}); got != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("SourceURL = %q, %v", got, err)
	}
	d.hosts.mu.Lock()
	defer d.hosts.mu.Unlock()
	if len(d.hosts.pending) != 0 {
		t.Fatal("a lookup was started")
	}
}

func TestSlowLookupIsBounded(t *testing.T) {
	clock, dns := newFakeClock(), newBlockingDNS()
	d := newDTSC(dns.lookup, clock.Now)
	if d.hosts.lookupTimeout >= d.hosts.callerWait || d.hosts.callerWait > 500*time.Millisecond {
		t.Fatalf("lookup may take %s and a caller may wait %s", d.hosts.lookupTimeout, d.hosts.callerWait)
	}
	started := time.Now()
	requireFinal(t, d, "", ErrUnavailable)
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("waited %s", waited)
	}
}

func TestLookupThatTimesOutReusesRecentAnswer(t *testing.T) {
	clock, dns := newFakeClock(), newBlockingDNS()
	d := newDTSC(answering("93.184.216.34"), clock.Now)
	d.hosts.lookupTimeout, d.hosts.callerWait = 10*time.Millisecond, 5*time.Second
	requireFinal(t, d, "93.184.216.34", nil)
	d.hosts.lookup = dns.lookup
	clock.Advance(answerLifetime)
	requireFinal(t, d, "93.184.216.34", nil)
}

// A lookup that has not finished has not failed, so it does not permit the
// older answer.
func TestUnfinishedLookupDoesNotReuseAnOlderAnswer(t *testing.T) {
	clock, dns := newFakeClock(), newBlockingDNS()
	d := newDTSC(answering("93.184.216.34"), clock.Now)
	d.hosts.lookupTimeout, d.hosts.callerWait = time.Minute, 10*time.Millisecond
	requireFinal(t, d, "93.184.216.34", nil)
	d.hosts.lookup = dns.lookup
	clock.Advance(answerLifetime)
	requireFinal(t, d, "", ErrUnavailable)
	close(dns.release)
}

func TestConcurrentLookupsAreBounded(t *testing.T) {
	clock, dns := newFakeClock(), newBlockingDNS()
	d := newDTSC(answering("93.184.216.34"), clock.Now)
	requireFinal(t, d, "93.184.216.34", nil)
	clock.Advance(answerLifetime)
	d.hosts.lookup = dns.lookup
	d.hosts.lookupTimeout, d.hosts.callerWait = time.Minute, time.Minute

	var callers sync.WaitGroup
	for i := range maxPendingLookups {
		callers.Go(func() {
			if _, err := d.SourceURL(t.Context(), fmt.Sprintf("dtsc://edge-%d.example/a", i), DTSCOptions{}); err != nil {
				t.Errorf("admitted lookup %d: %v", i, err)
			}
		})
	}
	for range maxRunningLookups {
		dns.waitStarted(t)
	}
	for deadline := time.Now().Add(testDeadline); ; time.Sleep(time.Millisecond) {
		d.hosts.mu.Lock()
		pending := len(d.hosts.pending)
		d.hosts.mu.Unlock()
		if pending == maxPendingLookups {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("%d pending lookups, want %d", pending, maxPendingLookups)
			break
		}
	}
	// One more is refused at once. It never ran, so it may not use the older
	// answer either.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if got, err := d.SourceURL(ctx, "dtsc://edge.example/a", DTSCOptions{}); got != "" || !errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("lookup over the limit = %q, %v, want ErrUnavailable at once", got, err)
	}
	close(dns.release)
	callers.Wait()
	if most := dns.most.Load(); most != maxRunningLookups {
		t.Fatalf("%d lookups ran at once, want %d", most, maxRunningLookups)
	}
	d.hosts.mu.Lock()
	defer d.hosts.mu.Unlock()
	if len(d.hosts.pending) != 0 {
		t.Fatalf("%d lookups are still pending", len(d.hosts.pending))
	}
}

func TestLookupThatNeverGotASlotKeepsNothing(t *testing.T) {
	clock := newFakeClock()
	d := newDTSC(answering("93.184.216.34"), clock.Now)
	d.hosts.lookupTimeout, d.hosts.callerWait = 10*time.Millisecond, 5*time.Second
	requireFinal(t, d, "93.184.216.34", nil)
	clock.Advance(answerLifetime)
	for range maxRunningLookups {
		d.hosts.slots <- struct{}{}
	}
	requireFinal(t, d, "", ErrUnavailable)
	for range maxRunningLookups {
		<-d.hosts.slots
	}
	requireFinal(t, d, "93.184.216.34", nil)
}

func TestCacheSizeIsBounded(t *testing.T) {
	clock := newFakeClock()
	var failing atomic.Bool
	d := newDTSC(func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "edge.example" || failing.Load() {
			return nil, errLookupFailed
		}
		return addrs("93.184.216.34"), nil
	}, clock.Now)
	requireFinal(t, d, "93.184.216.34", nil)
	for i := range maxCachedHosts * 2 {
		clock.Advance(time.Microsecond)
		if _, err := d.SourceURL(t.Context(), fmt.Sprintf("dtsc://name-%d.example/a", i), DTSCOptions{}); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	}
	d.hosts.mu.Lock()
	size := len(d.hosts.entries)
	d.hosts.mu.Unlock()
	if size != maxCachedHosts {
		t.Fatalf("%d cached hosts, want %d", size, maxCachedHosts)
	}
	// Names without an address do not push out an answer that can still be used.
	failing.Store(true)
	clock.Advance(answerLifetime)
	requireFinal(t, d, "93.184.216.34", nil)
}

func TestLeastRecentlyUsedAnswerIsDroppedFirst(t *testing.T) {
	clock, dns := newFakeClock(), &fakeDNS{}
	dns.set(nil, "93.184.216.34")
	d := newDTSC(dns.lookup, clock.Now)
	use := func(i int) {
		clock.Advance(time.Microsecond)
		if _, err := d.SourceURL(t.Context(), fmt.Sprintf("dtsc://name-%d.example/a", i), DTSCOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxCachedHosts {
		use(i)
	}
	use(0)
	use(maxCachedHosts)
	dns.requireCalls(t, maxCachedHosts+1)
	use(0)
	dns.requireCalls(t, maxCachedHosts+1)
	use(1)
	dns.requireCalls(t, maxCachedHosts+2)
}

func TestAnswerSizeIsBounded(t *testing.T) {
	var many []netip.Addr
	for i := range 4096 {
		many = append(many, netip.AddrFrom4([4]byte{93, 184, byte(i >> 8), byte(i)}))
	}
	d := newDTSC(func(context.Context, string) ([]netip.Addr, error) { return many, nil }, time.Now)
	if _, err := d.SourceURL(t.Context(), "dtsc://edge.example/a", DTSCOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := len(d.hosts.entries["edge.example"].addresses); got != maxAddressesPerHost {
		t.Fatalf("%d cached addresses, want %d", got, maxAddressesPerHost)
	}
}
