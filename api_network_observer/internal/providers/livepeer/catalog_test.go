package livepeer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDialCatalogKeepsNetworkAndEnvironmentDistinct(t *testing.T) {
	catalog, closeClient, err := DialCatalog(context.Background(), "http://127.0.0.1:1", "0x1111111111111111111111111111111111111111", "42161", "staging")
	if err != nil {
		t.Fatal(err)
	}
	defer closeClient()
	if catalog.ExpectedNetwork != "42161" || catalog.Environment != "staging" {
		t.Fatalf("swapped catalog namespace: network=%s environment=%s", catalog.ExpectedNetwork, catalog.Environment)
	}
}

func TestCatalogRefreshPacesCallsToRateLimitedRPC(t *testing.T) {
	var mu sync.Mutex
	var lastRequest time.Time
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		previous := lastRequest
		lastRequest = time.Now()
		mu.Unlock()
		if time.Since(previous) < 50*time.Millisecond {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}

		var request struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var result string
		switch request.Method {
		case "eth_chainId":
			result = "0xa4b1"
		case "eth_blockNumber":
			result = "0x1fad3f00"
		case "eth_call":
			var call struct {
				To    string `json:"to"`
				Input string `json:"input"`
			}
			if len(request.Params) != 2 || json.Unmarshal(request.Params[0], &call) != nil {
				http.Error(w, "invalid eth_call", http.StatusBadRequest)
				return
			}
			for key, value := range recordedCalls {
				if strings.EqualFold(key, call.To+":"+strings.TrimPrefix(call.Input, "0x")) {
					result = "0x" + value
					break
				}
			}
		}
		if result == "" {
			http.Error(w, "unexpected contract call", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	})
	upstream := httptest.NewServer(handler)
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	catalog, closeClient, err := DialCatalog(ctx, upstream.URL, recordedController, "42161", "production")
	if err != nil {
		t.Fatal(err)
	}
	defer closeClient()
	resources, err := catalog.List(ctx)
	if err != nil {
		t.Fatalf("catalog refresh against a rate-limited RPC failed: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("got %d resources, want 1", len(resources))
	}
}
