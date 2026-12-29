package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"

	"github.com/99designs/gqlgen/graphql/handler/testserver"
	"github.com/gorilla/websocket"
)

// openWebsocketServer serves the transport the way Bridge's /graphql/ws route
// does, with the client address taken from X-Test-IP. An initTimeout replaces
// the transport's own, which has to be set.
func openWebsocketServer(t *testing.T, initTimeout time.Duration) string {
	t.Helper()
	ws, ok := GraphQLWebsocketTransport(wsInitClients(t), wsInitSecret, nil, websocket.Upgrader{}, 0, nil, 0).(closeCodeWebsocket)
	if !ok {
		t.Fatal("unexpected transport type")
	}
	if initTimeout > 0 {
		if ws.InitTimeout <= 0 {
			t.Error("a connection may wait for connection_init without end")
		}
		ws.InitTimeout = initTimeout
	}
	srv := testserver.New()
	srv.AddTransport(ws)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxkeys.KeyClientIP, r.Header.Get("X-Test-IP"))))
	}))
	t.Cleanup(httpSrv.Close)
	return strings.Replace(httpSrv.URL, "http://", "ws://", 1)
}

// openWebsocket connects as ip and returns the connection, or the HTTP status
// that refused it.
func openWebsocket(t *testing.T, url, ip string) (*websocket.Conn, int) {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}}
	conn, resp, err := dialer.Dial(url, http.Header{"X-Test-IP": {ip}})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if resp == nil {
			t.Fatalf("dial: %v", err)
		}
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, 0
}

func initWebsocket(t *testing.T, conn *websocket.Conn, payload map[string]any) {
	t.Helper()
	if err := conn.WriteJSON(map[string]any{"type": "connection_init", "payload": payload}); err != nil {
		t.Fatal(err)
	}
	var answer struct {
		Type string `json:"type"`
	}
	if err := conn.ReadJSON(&answer); err != nil || answer.Type != "connection_ack" {
		t.Fatalf("connection_init answered %q, %v", answer.Type, err)
	}
}

// closeCode reads until the server closes conn.
func closeCode(t *testing.T, conn *websocket.Conn) int {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			var closed *websocket.CloseError
			if errors.As(err, &closed) {
				return closed.Code
			}
			t.Errorf("the connection was not closed: %v", err)
			return 0
		}
	}
}

func TestGraphQLWebsocketAnonymousConnectionsPerAddress(t *testing.T) {
	url := openWebsocketServer(t, 0)
	const visitor, other = "203.0.113.7", "203.0.113.8"

	// Signed-in connections of the address leave its anonymous ones free.
	signedIn := map[string]any{"Authorization": "Bearer " + sessionJWTIssuedAt(t, time.Now(), time.Now().Add(time.Hour))}
	for range 40 {
		conn, refused := openWebsocket(t, url, visitor)
		if refused != 0 {
			t.Fatalf("a signed-in connection was refused with %d", refused)
		}
		initWebsocket(t, conn, signedIn)
	}

	var silent *websocket.Conn
	for i := range 32 {
		conn, refused := openWebsocket(t, url, visitor)
		if refused != 0 {
			t.Fatalf("anonymous connection %d was refused with %d", i+1, refused)
		}
		if silent == nil {
			silent = conn // never sends connection_init
		} else {
			initWebsocket(t, conn, nil)
		}
	}
	if _, refused := openWebsocket(t, url, visitor); refused != http.StatusTooManyRequests {
		t.Fatalf("anonymous connection 33 answered %d, want 429", refused)
	}
	if _, refused := openWebsocket(t, url, other); refused != 0 {
		t.Fatalf("another address was refused with %d", refused)
	}

	if err := silent.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, refused := openWebsocket(t, url, visitor); refused == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a closed connection still counts")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGraphQLWebsocketClosesConnectionWithoutInit(t *testing.T) {
	conn, _ := openWebsocket(t, openWebsocketServer(t, 50*time.Millisecond), "203.0.113.7")
	if code := closeCode(t, conn); code != websocket.CloseProtocolError {
		t.Fatalf("closed with %d, want %d", code, websocket.CloseProtocolError)
	}
}

// The announced length alone closes the connection: the client never sends the
// rest of the message.
func TestGraphQLWebsocketRefusesLargeMessages(t *testing.T) {
	for name, afterInit := range map[string]bool{"before connection_init": false, "after connection_init": true} {
		t.Run(name, func(t *testing.T) {
			conn, _ := openWebsocket(t, openWebsocketServer(t, 0), "203.0.113.7")
			if afterInit {
				initWebsocket(t, conn, nil)
			}
			// A masked text frame of 3 MiB.
			if _, err := conn.NetConn().Write([]byte{0x81, 0x80 | 127, 0, 0, 0, 0, 0, 0x30, 0, 0, 1, 2, 3, 4, '{'}); err != nil {
				t.Fatal(err)
			}
			if code := closeCode(t, conn); code != websocket.CloseMessageTooBig {
				t.Fatalf("closed with %d, want %d", code, websocket.CloseMessageTooBig)
			}
		})
	}
}

func TestGraphQLWebsocketAcceptsMessagesUpToTheLimit(t *testing.T) {
	conn, _ := openWebsocket(t, openWebsocketServer(t, 0), "203.0.113.7")
	initWebsocket(t, conn, map[string]any{"padding": strings.Repeat("x", MaxGraphQLRequestBytes-1024)})
}
