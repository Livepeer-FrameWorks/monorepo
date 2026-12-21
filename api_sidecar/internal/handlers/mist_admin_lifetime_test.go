package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A connection that the proxy opened lives no longer than the session that
// opened it: it ends when the session expires, is refused, or cannot be checked.
func TestMistAdminProxyEndsConnectionsWithTheirSession(t *testing.T) {
	valid := func(expiresIn time.Duration) (*ipcpb.EdgeMistAdminSessionResponse, error) {
		return &ipcpb.EdgeMistAdminSessionResponse{Valid: true, ExpiresAt: time.Now().Add(expiresIn).Unix()}, nil
	}
	for _, tc := range []struct {
		name  string
		first time.Duration
		then  func() (*ipcpb.EdgeMistAdminSessionResponse, error)
		stays bool
	}{
		{"session holds", time.Hour, func() (*ipcpb.EdgeMistAdminSessionResponse, error) { return valid(time.Hour) }, true},
		{"session revoked", time.Hour, func() (*ipcpb.EdgeMistAdminSessionResponse, error) {
			return &ipcpb.EdgeMistAdminSessionResponse{}, nil
		}, false},
		{"session cannot be checked", time.Hour, func() (*ipcpb.EdgeMistAdminSessionResponse, error) {
			return nil, errors.New("control stream disconnected")
		}, false},
		{"session expired", 2 * time.Second, func() (*ipcpb.EdgeMistAdminSessionResponse, error) { return valid(-time.Second) }, false},
	} {
		for _, kind := range []string{"control WebSocket", "media WebSocket", "media response"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				m := newLoginMist(t)
				m.holdWS = true
				m.serveMedia = func(w http.ResponseWriter, r *http.Request, _ mistMediaRequest) {
					if kind != "media response" {
						serveIdleWebSocket(w, r)
						return
					}
					_, _ = io.WriteString(w, "part")
					_ = http.NewResponseController(w).Flush()
					<-r.Context().Done()
				}
				previous := mistAdminRecheckInterval
				mistAdminRecheckInterval = 50 * time.Millisecond
				t.Cleanup(func() { mistAdminRecheckInterval = previous })
				front := m.adminServer(t, nil)
				var checks atomic.Int32
				validateMistAdminSession = func(context.Context, string) (*ipcpb.EdgeMistAdminSessionResponse, error) {
					if checks.Add(1) == 1 {
						return valid(tc.first)
					}
					return tc.then()
				}

				ended := make(chan struct{})
				switch kind {
				case "media response":
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL+"/_mist/http/LSP_1/live.mp4", http.NoBody)
					if err != nil {
						t.Fatal(err)
					}
					req.Host, req.Header = "edge.test", adminHeaders("edge.test", nil)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = resp.Body.Close() })
					go func() { _, _ = io.Copy(io.Discard, resp.Body); close(ended) }()
				default:
					target := "/_mist/ws"
					if kind == "media WebSocket" {
						target = "/_mist/http/LSP_1/live.mp4"
					}
					conn := adminDial(t, front, target, "edge.test", nil)
					go func() { _, _, _ = conn.ReadMessage(); close(ended) }()
				}

				if tc.stays {
					select {
					case <-ended:
						t.Fatal("connection of a valid session ended")
					case <-time.After(400 * time.Millisecond):
					}
					if checks.Load() < 3 {
						t.Fatalf("an open connection was checked %d times", checks.Load())
					}
					return
				}
				select {
				case <-ended:
				case <-time.After(4 * time.Second):
					t.Fatal("connection outlived its session")
				}
			})
		}
	}
}

func serveIdleWebSocket(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
	}
}
