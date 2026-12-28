package worker

import "sync"

// The lanes are separate so that certificates for the platform's own names
// never wait behind customer domains, however many of those fail.
const (
	platformOrderLimit = 2
	tenantOrderLimit   = 4
)

// orderLane runs certificate work in the background, in submission order and
// at most limit at a time.
type orderLane struct {
	limit   int
	mu      sync.Mutex
	queue   []laneWork
	known   map[string]struct{}
	running int
}

type laneWork struct {
	key  string
	work func()
}

func newOrderLane(limit int) *orderLane {
	return &orderLane{limit: limit, known: map[string]struct{}{}}
}

// submit does nothing while work with the same key waits or runs; the next
// pass submits it again.
func (l *orderLane) submit(key string, work func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, known := l.known[key]; known {
		return
	}
	l.known[key] = struct{}{}
	l.queue = append(l.queue, laneWork{key: key, work: work})
	if l.running < l.limit {
		l.running++
		go l.drain()
	}
}

func (l *orderLane) drain() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.queue) > 0 {
		next := l.queue[0]
		l.queue = l.queue[1:]
		l.mu.Unlock()
		next.work()
		l.mu.Lock()
		delete(l.known, next.key)
	}
	l.running--
}
