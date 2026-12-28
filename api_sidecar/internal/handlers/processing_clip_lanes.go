package handlers

import (
	"context"
	"sync"
	"time"
)

// A clip of expiring media (mist.ClipSourceExpires) takes no processing slot:
// its media would leave the source while uploads and chapters hold the slots.
// It passes three lanes instead, each with its own places per node and per
// account, so clips take nothing from the slots and one account cannot take
// every place.
var (
	// clipHoldLane bounds the cuts on disk whose clips are being worked on.
	clipHoldLane = newClipLane(64, 16)
	// clipCutLane bounds the reads of live media.
	clipCutLane = newClipLane(4, 2)
	// clipPublishLane bounds the processing streams that remux a cut.
	clipPublishLane = newClipLane(3, 2)
)

// clipLaneMaxHeadStart is the longest a clip whose media expires earlier can
// pass one that arrived before it, so media that never expires still gets its
// turn.
const clipLaneMaxHeadStart = 10 * time.Minute

// clipLane admits a fixed number of clips at once. A freed place goes to an
// account below its own bound: first to the account with the fewest places,
// then to the clip whose media expires first, then to the clip that came first.
type clipLane struct {
	places     int
	perAccount int

	mu      sync.Mutex
	inUse   int
	running map[string]int
	waiting []*clipLaneWaiter
}

type clipLaneWaiter struct {
	account  string
	due      time.Time
	admitted chan struct{}
}

func newClipLane(places, perAccount int) *clipLane {
	return &clipLane{places: places, perAccount: perAccount, running: make(map[string]int)}
}

// enter takes a place, waiting until one is free for the account or ctx ends.
// onWait is called once when the clip has to wait. release returns the place
// and is safe to call more than once.
func (l *clipLane) enter(ctx context.Context, account string, expires time.Time, onWait func()) (release func(), err error) {
	if ctx.Err() != nil {
		return func() {}, context.Cause(ctx)
	}
	due := time.Now().Add(clipLaneMaxHeadStart)
	if !expires.IsZero() && expires.Before(due) {
		due = expires
	}
	w := &clipLaneWaiter{account: account, due: due, admitted: make(chan struct{})}
	l.mu.Lock()
	l.waiting = append(l.waiting, w)
	l.admitLocked()
	l.mu.Unlock()

	var once sync.Once
	release = func() { once.Do(func() { l.leave(account) }) }
	select {
	case <-w.admitted:
		return release, nil
	default:
	}
	if onWait != nil {
		onWait()
	}
	select {
	case <-w.admitted:
		return release, nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	for i, other := range l.waiting {
		if other == w {
			l.waiting = append(l.waiting[:i], l.waiting[i+1:]...)
			l.mu.Unlock()
			return func() {}, context.Cause(ctx)
		}
	}
	l.mu.Unlock()
	// The place was given in the same moment; hand it on.
	release()
	return func() {}, context.Cause(ctx)
}

func (l *clipLane) leave(account string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inUse--
	if l.running[account]--; l.running[account] == 0 {
		delete(l.running, account)
	}
	l.admitLocked()
}

func (l *clipLane) admitLocked() {
	for l.inUse < l.places {
		best := -1
		for i, w := range l.waiting {
			if l.running[w.account] >= l.perAccount {
				continue
			}
			if best < 0 || l.beforeLocked(w, l.waiting[best]) {
				best = i
			}
		}
		if best < 0 {
			return
		}
		w := l.waiting[best]
		l.waiting = append(l.waiting[:best], l.waiting[best+1:]...)
		l.inUse++
		l.running[w.account]++
		close(w.admitted)
	}
}

func (l *clipLane) beforeLocked(a, b *clipLaneWaiter) bool {
	if ra, rb := l.running[a.account], l.running[b.account]; ra != rb {
		return ra < rb
	}
	return a.due.Before(b.due)
}
