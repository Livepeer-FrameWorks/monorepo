package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// quiescer finishes the connections an http.Server has accepted before the
// server shuts down. http.Server.Shutdown closes a connection whose request it
// has not read yet, and a client that does not wait for the answer never
// learns that its request was dropped.
type quiescer struct {
	net.Listener
	deadline   interface{ SetDeadline(time.Time) error }
	mustAnswer func(*http.Request) bool

	stopping  chan struct{} // closed when no more connections may be accepted
	parked    chan struct{} // closed when Accept has seen that
	closed    chan struct{} // closed with the listener
	parkOnce  sync.Once
	closeOnce sync.Once

	mu         sync.Mutex
	unanswered map[net.Conn]unansweredConn
	changed    chan struct{} // signalled when a connection leaves unanswered or is marked optional
}

type unansweredConn struct {
	since time.Time
	// unread is a connection whose request has not arrived.
	unread bool
	// optional is a request that mustAnswer did not select.
	optional bool
}

// silentAfter is the age from which a connection without a request counts as
// one that a client opened in advance, and not as one with a request under way.
const silentAfter = time.Second

type connKey struct{}

// quiesceable wraps the listener and the handler of srv, before srv serves. It
// returns nil for a listener whose Accept cannot be interrupted.
func quiesceable(lis net.Listener, srv *http.Server, mustAnswer func(*http.Request) bool) *quiescer {
	deadline, ok := lis.(interface{ SetDeadline(time.Time) error })
	if !ok {
		return nil
	}
	q := &quiescer{
		Listener: lis, deadline: deadline, mustAnswer: mustAnswer,
		stopping: make(chan struct{}), parked: make(chan struct{}), closed: make(chan struct{}),
		unanswered: make(map[net.Conn]unansweredConn), changed: make(chan struct{}, 1),
	}
	srv.ConnState = q.track
	srv.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, connKey{}, conn)
	}
	handler := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q.mustAnswer == nil || !q.mustAnswer(r) {
			q.markOptional(r)
		}
		handler.ServeHTTP(w, r)
	})
	return q
}

// Accept leaves connections in the socket's queue once quiesce has begun, and
// then returns when the listener closes. The server calls it again only after it
// has reported the previous connection to track, so no accepted connection is
// missing there once Accept is parked.
func (q *quiescer) Accept() (net.Conn, error) {
	conn, err := q.Listener.Accept()
	if err == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
		return conn, err
	}
	<-q.stopping
	q.parkOnce.Do(func() { close(q.parked) })
	<-q.closed
	return nil, net.ErrClosed
}

func (q *quiescer) Close() error {
	q.closeOnce.Do(func() { close(q.closed) })
	return q.Listener.Close()
}

// track is the server's ConnState hook.
func (q *quiescer) track(conn net.Conn, state http.ConnState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch state {
	case http.StateNew, http.StateActive:
		q.unanswered[conn] = unansweredConn{since: time.Now(), unread: state == http.StateNew}
	case http.StateIdle, http.StateHijacked, http.StateClosed:
		delete(q.unanswered, conn)
		q.signal()
	}
}

func (q *quiescer) markOptional(r *http.Request) {
	conn, ok := r.Context().Value(connKey{}).(net.Conn)
	if !ok {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if entry, tracked := q.unanswered[conn]; tracked {
		entry.optional = true
		q.unanswered[conn] = entry
		q.signal()
	}
}

func (q *quiescer) signal() {
	select {
	case q.changed <- struct{}{}:
	default:
	}
}

// waiting reports whether a connection is unanswered: any, or only one whose
// request must be answered or was still under way when quiesce began.
func (q *quiescer) waiting(began time.Time, any bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, conn := range q.unanswered {
		silent := conn.unread && began.Sub(conn.since) > silentAfter
		if any || !conn.optional && !silent {
			return true
		}
	}
	return false
}

// quiesce stops accepting and waits until every accepted connection has had its
// request answered: up to limit for all of them, and up to mustLimit for those
// that must be answered.
func (q *quiescer) quiesce(limit, mustLimit time.Duration) {
	began := time.Now()
	all, must := time.NewTimer(limit), time.NewTimer(mustLimit)
	defer all.Stop()
	defer must.Stop()
	close(q.stopping)
	if err := q.deadline.SetDeadline(time.Unix(1, 0)); err != nil {
		return
	}
	select {
	case <-q.parked:
	case <-must.C:
		return
	}
	for any := true; q.waiting(began, any); {
		select {
		case <-q.changed:
		case <-all.C:
			any = false
		case <-must.C:
			return
		}
	}
}
