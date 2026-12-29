package middleware

import (
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"

	"github.com/gorilla/websocket"
)

const (
	// websocketInitTimeout is how long an upgraded connection may take to send
	// connection_init, which clients send as soon as the socket opens.
	websocketInitTimeout = 30 * time.Second

	// maxAnonymousWebsocketsPerIP is how many connections one client address
	// may hold without an identity on one Bridge instance. A connection counts
	// until it authenticates, so signed-in users who share an address do not
	// use it up.
	maxAnonymousWebsocketsPerIP = 32
)

// ErrWebsocketMessageTooLarge closes a connection whose client announced a
// message over MaxGraphQLRequestBytes, the limit of a request over HTTP.
var ErrWebsocketMessageTooLarge = &WebsocketInitError{Code: websocket.CloseMessageTooBig, Reason: "message too large"}

var errWebsocketMessageTooLarge = errors.New("websocket: message too large")

// anonymousWebsockets counts the connections of each client address that have
// no identity.
type anonymousWebsockets struct {
	mu    sync.Mutex
	limit int
	open  map[string]int
}

func newAnonymousWebsockets(limit int) *anonymousWebsockets {
	return &anonymousWebsockets{limit: limit, open: map[string]int{}}
}

// acquire counts a connection of the client address key, or reports that the
// address is at its limit. The connection stops counting at the first call of
// release.
func (a *anonymousWebsockets) acquire(key string) (release func(), ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open[key] >= a.limit {
		return nil, false
	}
	a.open[key]++
	return sync.OnceFunc(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.open[key]--; a.open[key] <= 0 {
			delete(a.open, key)
		}
	}), true
}

// websocketClientKey is the rate-limit key of the address that opened r: the
// address Bridge resolved behind its trusted proxies, else the peer's.
func websocketClientKey(r *http.Request) string {
	ip := ctxkeys.GetClientIP(r.Context())
	if ip == "" {
		ip = r.RemoteAddr
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			ip = host
		}
	}
	return sharedmw.IPRateLimitKey(ip)
}

// messageSizeGuard follows the frame headers in the bytes a client sends and
// reports a message as soon as its frames announce more than limit bytes, so
// it is refused before its payload is read. gqlgen gives no access to the
// connection's own read limit. Bridge does not negotiate compression, so the
// announced length is the length of the message.
type messageSizeGuard struct {
	limit   uint64
	message uint64 // announced bytes of the current message
	header  []byte // bytes of an incomplete frame header
	payload uint64 // payload bytes left in the current frame
}

func (g *messageSizeGuard) follow(p []byte) error {
	for len(p) > 0 {
		if g.payload > 0 {
			n := min(g.payload, uint64(len(p)))
			g.payload -= n
			p = p[n:]
			continue
		}
		g.header = append(g.header, p[0])
		p = p[1:]
		length, complete := frameLength(g.header)
		if !complete {
			continue
		}
		opcode := g.header[0] & 0x0f
		g.header = g.header[:0]
		g.payload = length
		if opcode >= websocket.CloseMessage {
			continue // control frames may arrive between the frames of a message
		}
		if opcode != 0 {
			g.message = 0
		}
		if length > g.limit || g.message+length > g.limit {
			return errWebsocketMessageTooLarge
		}
		g.message += length
	}
	return nil
}

// frameLength returns the payload length of a frame header, and whether the
// header is complete.
func frameLength(header []byte) (uint64, bool) {
	if len(header) < 2 {
		return 0, false
	}
	length, extended := uint64(header[1]&0x7f), 0
	switch length {
	case 126:
		extended = 2
	case 127:
		extended = 8
	}
	size := 2 + extended
	if header[1]&0x80 != 0 {
		size += 4 // masking key
	}
	if len(header) < size {
		return 0, false
	}
	if extended > 0 {
		length = 0
		for _, b := range header[2 : 2+extended] {
			length = length<<8 | uint64(b)
		}
	}
	return length, true
}
