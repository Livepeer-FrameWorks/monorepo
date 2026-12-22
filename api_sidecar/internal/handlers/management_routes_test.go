package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The CLI lists an edge's active streams through Helmsman's loopback
// management listener, which holds the Mist login the CLI never sees.
func TestEdgeStreamsManagementRouteListsActiveStreams(t *testing.T) {
	gin.SetMode(gin.TestMode)
	client := fakeMistServer(t, map[string]any{
		"active_streams": map[string]any{"live+show": map[string]any{"viewers": 2.0, "source": "https://user:pass@origin.example/live?key=1"}},
	})
	setMonitor(t, monitorWithMistRuntime(client))
	router := gin.New()
	RegisterManagementMistRoutes(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/mist/streams", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /mist/streams = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Streams []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Streams) != 1 || body.Streams[0].Name != "live+show" || body.Streams[0].Source != "https://origin.example" {
		t.Fatalf("streams = %+v, want live+show with its source's host and no credentials", body.Streams)
	}
}
