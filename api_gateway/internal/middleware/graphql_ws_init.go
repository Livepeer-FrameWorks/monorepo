package middleware

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"frameworks/api_gateway/internal/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/gorilla/websocket"
)

// Close codes of a connection_init the gateway rejects.
const (
	// WebsocketCloseForbidden rejects an Authorization value that does not
	// authenticate: graphql-transport-ws names 4403 Forbidden for a rejected
	// connection_init. The gateway rejects that credential again on every
	// reconnect, but the graphql-ws client library retries 4403 by default,
	// since it expects access may be granted on a later attempt. A client stops
	// only by its own choice: the TypeScript and Python SDKs end with an
	// authentication error on a 4403 before connection_ack, and the webapp
	// refreshes its session before each reconnect and signs out when the
	// refresh is refused.
	WebsocketCloseForbidden = 4403
	// WebsocketCloseTryAgainLater rejects a connection whose credential could
	// not be checked because the authentication backend failed. It is RFC
	// 6455's 1013 Try Again Later; graphql-ws clients reconnect after it,
	// where they treat 4500 as fatal.
	WebsocketCloseTryAgainLater = 1013
)

// WebsocketInitError rejects a connection_init with a close code and reason.
type WebsocketInitError struct {
	Code   int
	Reason string
}

func (e *WebsocketInitError) Error() string { return e.Reason }

var (
	// ErrWebsocketInvalidAuthorization rejects an Authorization value that
	// is malformed or does not authenticate.
	ErrWebsocketInvalidAuthorization = &WebsocketInitError{Code: WebsocketCloseForbidden, Reason: "Forbidden"}
	// ErrWebsocketAuthUnavailable rejects a connection whose Authorization
	// value could not be checked; the client should reconnect.
	ErrWebsocketAuthUnavailable = &WebsocketInitError{Code: WebsocketCloseTryAgainLater, Reason: "authentication unavailable"}
)

// GraphQLWebsocketTransport is Bridge's GraphQL WebSocket transport:
// graphql-transport-ws (and legacy graphql-ws) with GraphQLWebsocketInit
// resolving the caller, and the close code of a rejected connection_init
// taken from the WebsocketInitError that rejected it.
//
// keepAlive is the interval of server keepalives on an idle connection, which
// must stay under the idle timeout of every proxy in front of Bridge. gqlgen
// sends them per protocol from separate settings: KeepAlivePingInterval sends
// "ka" on graphql-ws only, and PingPongInterval sends "ping" on
// graphql-transport-ws only, closing a connection that sends no "pong" within
// twice the interval.
//
// An authenticated connection stays bound to the credential it authenticated
// with: it closes with 4403 at the session's expiry, when sessions closes the
// connections of a revoked API token or a signed-out user, and when a
// re-check every revalidateEvery finds the credential no longer
// authenticates. Closing the connection ends every subscription on it, and
// no subscription delivers an event once its credential was found revoked.
//
// Anyone can open a connection, so one without an identity counts against its
// client address (maxAnonymousWebsocketsPerIP), a connection that never sends
// connection_init is closed (websocketInitTimeout), and a message over
// MaxGraphQLRequestBytes closes the connection with 1009.
func GraphQLWebsocketTransport(serviceClients *clients.ServiceClients, jwtSecret []byte, logger logging.Logger, upgrader websocket.Upgrader, keepAlive time.Duration, sessions *WebsocketSessions, revalidateEvery time.Duration) graphql.Transport {
	identity := websocketIdentityWatch{
		serviceClients: serviceClients,
		jwtSecret:      jwtSecret,
		logger:         logger,
		sessions:       sessions,
		interval:       revalidateEvery,
	}
	sessions.useCheck(identity.check)
	return closeCodeWebsocket{
		Websocket: transport.Websocket{
			KeepAlivePingInterval: keepAlive,
			PingPongInterval:      keepAlive,
			Upgrader:              upgrader,
			InitFunc:              GraphQLWebsocketInit(serviceClients, jwtSecret, logger),
			InitTimeout:           websocketInitTimeout,
		},
		identity:  identity,
		anonymous: newAnonymousWebsockets(maxAnonymousWebsocketsPerIP),
	}
}

// closeCodeWebsocket is gqlgen's WebSocket transport with Bridge's close
// codes. gqlgen closes a connection with 1000 "terminated" both when its
// InitFunc fails and when the context InitFunc returned ends, and offers no
// way to choose the code, so this transport wraps the hijacked connection and
// rewrites that close frame to the code and reason of the WebsocketInitError
// that ended the connection. Everything else passes through.
type closeCodeWebsocket struct {
	transport.Websocket
	identity  websocketIdentityWatch
	anonymous *anonymousWebsockets
}

func (t closeCodeWebsocket) Do(w http.ResponseWriter, r *http.Request, exec graphql.GraphExecutor) {
	release, ok := t.anonymous.acquire(websocketClientKey(r))
	if !ok {
		http.Error(w, "too many open connections without a sign-in", http.StatusTooManyRequests)
		return
	}
	defer release()

	// gqlgen returns from Do once the connection is closed; ending connCtx
	// then stops the identity watch.
	connCtx, endConn := context.WithCancel(r.Context())
	defer endConn()
	r = r.WithContext(connCtx)

	rejection := &initRejection{}
	inner := t.Websocket
	if init := inner.InitFunc; init != nil {
		inner.InitFunc = func(ctx context.Context, payload transport.InitPayload) (context.Context, *transport.InitPayload, error) {
			ctx, ack, err := init(ctx, payload)
			if err == nil {
				ctx, err = t.bindIdentity(ctx, rejection)
			}
			if _, identified := websocketIdentityFrom(ctx); identified && err == nil {
				release()
			}
			var initErr *WebsocketInitError
			if errors.As(err, &initErr) {
				rejection.set(initErr)
			}
			return ctx, ack, err
		}
	}
	inner.Do(&rejectionResponseWriter{ResponseWriter: w, rejection: rejection}, r, exec)
}

// bindIdentity keeps the connection that ctx authenticated bound to its
// credential. The connection is registered before connection_ack, so a
// revocation that arrives from then on reaches it before any subscription
// starts; one that arrived after its credential was checked rejects it with
// ErrWebsocketCredentialRevoked.
func (t closeCodeWebsocket) bindIdentity(ctx context.Context, rejection *initRejection) (context.Context, error) {
	id, ok := websocketIdentityFrom(ctx)
	if !ok {
		return ctx, nil
	}
	ctx, closeConn := context.WithCancel(ctx)
	gate := newWebsocketGate()
	ctx = context.WithValue(ctx, websocketGateKey{}, gate)
	// The gate closes first, so no subscription delivers another event while
	// the close frame is written.
	closeWith := func(reason *WebsocketInitError) {
		gate.close()
		rejection.set(reason)
		closeConn()
	}
	unregister, revoked := t.identity.sessions.register(&websocketSession{id: id, close: closeWith})
	if revoked {
		gate.close()
		closeConn()
		return ctx, ErrWebsocketCredentialRevoked
	}
	go func() {
		defer unregister()
		t.identity.watch(ctx, id, closeWith)
	}()
	return ctx, nil
}

// initRejection carries the WebsocketInitError that ends a connection, at
// connection_init or later, to the connection wrapper. It is taken by the
// first close frame written after it is set.
type initRejection struct {
	mu  sync.Mutex
	err *WebsocketInitError
}

func (r *initRejection) set(err *WebsocketInitError) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

// takeFor returns the rejection when frame is a close frame, and clears it.
func (r *initRejection) takeFor(frame []byte) *WebsocketInitError {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil || !isCloseFrame(frame) {
		return nil
	}
	err := r.err
	r.err = nil
	return err
}

// isCloseFrame reports whether frame starts with a final close frame header.
// Server frames are unmasked and gorilla writes each control frame, header
// and payload, in one Write.
func isCloseFrame(frame []byte) bool {
	const finClose = 0x80 | websocket.CloseMessage
	return len(frame) >= 2 && frame[0] == finClose
}

// closeFrame encodes an unmasked server close frame.
func closeFrame(code int, reason string) []byte {
	payload := websocket.FormatCloseMessage(code, reason)
	// Control frame payloads are at most 125 bytes: the 2-byte code plus the
	// reason.
	if len(payload) > 125 {
		payload = payload[:125]
	}
	frame := make([]byte, 0, 2+len(payload))
	frame = append(frame, 0x80|websocket.CloseMessage, byte(len(payload)))
	return append(frame, payload...)
}

type rejectionResponseWriter struct {
	http.ResponseWriter
	rejection *initRejection
}

func (w *rejectionResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("websocket: response does not implement http.Hijacker")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &rejectionConn{Conn: conn, rejection: w.rejection, incoming: messageSizeGuard{limit: MaxGraphQLRequestBytes}}, rw, nil
}

type rejectionConn struct {
	net.Conn
	rejection *initRejection
	incoming  messageSizeGuard
}

func (c *rejectionConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if tooLarge := c.incoming.follow(p[:n]); tooLarge != nil {
		c.rejection.set(ErrWebsocketMessageTooLarge)
		return 0, tooLarge
	}
	return n, err
}

func (c *rejectionConn) Write(p []byte) (int, error) {
	if rejected := c.rejection.takeFor(p); rejected != nil {
		if _, err := c.Conn.Write(closeFrame(rejected.Code, rejected.Reason)); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return c.Conn.Write(p)
}

// GraphQLWebsocketInit resolves the caller of a GraphQL WebSocket connection.
//
// Identity comes from, in order: the connection payload's Authorization
// value, the access_token cookie captured at upgrade, and the X-Wallet-*
// headers of the upgrade request.
//
// An Authorization value that is present but does not authenticate closes
// the connection with 4403 before connection_ack, so a client holding an
// expired or revoked token learns it instead of silently running as
// anonymous. This holds even when the upgrade also carries a valid cookie:
// the Authorization value names the identity the client asked for, and the
// gateway never substitutes a different credential for it. An Authorization
// value that could not be checked because the authentication backend failed
// closes with 1013, which clients retry. A session token whose user signed
// out does not authenticate; when Commodore cannot say whether it did, the
// locally verified session token is accepted and the connection's re-checks
// ask again.
//
// The cookie and wallet paths stay lenient: a connection with no valid
// credential there is anonymous, and GraphQLOperationAuth limits it to public
// operations.
func GraphQLWebsocketInit(serviceClients *clients.ServiceClients, jwtSecret []byte, logger logging.Logger) transport.WebsocketInitFunc {
	return func(ctx context.Context, initPayload transport.InitPayload) (context.Context, *transport.InitPayload, error) {
		if header := initPayload.Authorization(); header != "" {
			token, ok := bearerToken(header)
			if !ok {
				reportAuthFailure(ctx, AuthFailureInvalidCredential)
				return ctx, nil, ErrWebsocketInvalidAuthorization
			}
			result, err := authenticateWebsocketBearer(ctx, token, serviceClients, jwtSecret)
			if errors.Is(err, ErrAuthBackendUnavailable) {
				if logger != nil {
					logger.WithError(err).Warn("WebSocket authentication backend unavailable")
				}
				if result == nil {
					return ctx, nil, ErrWebsocketAuthUnavailable
				}
			} else if errors.Is(err, ErrAccountDeactivated) {
				return ctx, nil, ErrWebsocketAccountDeactivated
			} else if err != nil {
				if !lapsedCredential(err) {
					reportAuthFailure(ctx, AuthFailureInvalidCredential)
				}
				return ctx, nil, ErrWebsocketInvalidAuthorization
			}
			ctx = withWebsocketIdentity(ApplyAuthToContext(ctx, result), bearerIdentity(token, result))
			return ctx, &initPayload, nil
		}

		if cookieToken, ok := ctx.Value(ctxkeys.KeyWSCookieToken).(string); ok && cookieToken != "" {
			result, err := authenticateWebsocketBearer(ctx, cookieToken, serviceClients, jwtSecret)
			if errors.Is(err, auth.ErrSessionStateUnavailable) {
				return ctx, nil, ErrWebsocketAuthUnavailable
			}
			if result != nil && (err == nil || errors.Is(err, ErrAuthBackendUnavailable)) {
				ctx = withWebsocketIdentity(ApplyAuthToContext(ctx, result), bearerIdentity(cookieToken, result))
			}
			return ctx, &initPayload, nil
		}

		if req, ok := ctx.Value(ctxkeys.KeyHTTPRequest).(*http.Request); ok && req != nil && req.Header.Get("X-Wallet-Address") != "" {
			if result, err := authenticateWallet(ctx, req, serviceClients, jwtSecret, logger); err == nil {
				id := bearerIdentity(result.JWTToken, result)
				ctx = withWebsocketIdentity(ApplyAuthToContext(ctx, result), id)
			} else if _, limited := grpcutil.SignupRateLimited(err); !limited && !errors.Is(err, ErrAuthBackendUnavailable) {
				reportAuthFailure(ctx, AuthFailureInvalidCredential)
			}
		}

		return ctx, &initPayload, nil
	}
}
