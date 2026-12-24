package mcpspoke

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_consultant/internal/chat"
	"frameworks/api_consultant/internal/knowledge"
	"frameworks/api_consultant/internal/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/llm"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/search"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"frameworks/api_consultant/internal/metering"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type fakeKnowledgeStore struct {
	chunks []knowledge.Chunk
}

func (s *fakeKnowledgeStore) Search(_ context.Context, tenantID string, _ []float32, limit int) ([]knowledge.Chunk, error) {
	return s.search(tenantID, limit)
}

func (s *fakeKnowledgeStore) HybridSearch(_ context.Context, tenantID string, _ []float32, _ string, limit int) ([]knowledge.Chunk, error) {
	return s.search(tenantID, limit)
}

func (s *fakeKnowledgeStore) search(tenantID string, limit int) ([]knowledge.Chunk, error) {
	if limit <= 0 {
		limit = 5
	}
	var filtered []knowledge.Chunk
	for _, chunk := range s.chunks {
		if chunk.TenantID == tenantID {
			chunk.Similarity = 0.91
			filtered = append(filtered, chunk)
		}
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered, nil
}

type fakeEmbedder struct{}

func (f fakeEmbedder) EmbedQuery(_ context.Context, query string) ([]float32, error) {
	length := float32(len(query))
	return []float32{length, length / 2, 1}, nil
}

type fakeSearchProvider struct {
	results []search.Result
}

func (p *fakeSearchProvider) Search(_ context.Context, _ string, _ search.SearchOptions) ([]search.Result, error) {
	return p.results, nil
}

func spokeTestServer(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	srv := NewServer(cfg)
	handler := mcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

func spokeClient(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestSpoke_ListTools(t *testing.T) {
	ts := spokeTestServer(t, Config{})
	session := spokeClient(t, ts.URL)

	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make(map[string]bool)
	for _, tool := range result.Tools {
		names[tool.Name] = true
		if tool.Title == "" || tool.Annotations == nil {
			t.Errorf("tool %s is missing title or annotations", tool.Name)
		}
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal %s schema: %v", tool.Name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatalf("decode %s schema: %v", tool.Name, err)
		}
		for propertyName, raw := range schema["properties"].(map[string]any) {
			property := raw.(map[string]any)
			if property["description"] == nil || property["description"] == "required" {
				t.Errorf("tool %s property %s has unusable description", tool.Name, propertyName)
			}
		}
	}
	for _, expected := range []string{"search_knowledge", "search_web", "ask_consultant"} {
		if !names[expected] {
			t.Fatalf("expected %s tool", expected)
		}
	}
	if len(result.Tools) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(result.Tools))
	}
}

func TestSpoke_SearchKnowledge(t *testing.T) {
	store := &fakeKnowledgeStore{
		chunks: []knowledge.Chunk{
			{
				TenantID:    "tenant-a",
				SourceURL:   "https://example.com/doc",
				SourceTitle: "Test Doc",
				Text:        "How to configure stream latency settings",
			},
		},
	}

	ts := spokeTestServer(t, Config{
		Knowledge: store,
		Embedder:  fakeEmbedder{},
	})
	session := spokeClient(t, ts.URL)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "search_knowledge",
		Arguments: map[string]any{
			"tenant_id": "tenant-a",
			"query":     "latency",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %+v", result.Content)
	}

	text := extractText(result)
	var resp searchKnowledgeResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(resp.Results))
	}
	if resp.Results[0].Title != "Test Doc" {
		t.Fatalf("expected title 'Test Doc', got %q", resp.Results[0].Title)
	}
}

func TestSpoke_SearchKnowledge_MissingTenantID(t *testing.T) {
	ts := spokeTestServer(t, Config{
		Knowledge: &fakeKnowledgeStore{},
		Embedder:  fakeEmbedder{},
	})
	session := spokeClient(t, ts.URL)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "search_knowledge",
		Arguments: map[string]any{
			"query": "test",
		},
	})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected IsError for missing required tenant_id")
	}
}

func TestSpoke_SearchWeb(t *testing.T) {
	ts := spokeTestServer(t, Config{
		SearchProvider: &fakeSearchProvider{
			results: []search.Result{
				{Title: "Docs", URL: "https://docs.example.com", Content: "Streaming guide", Score: 0.9},
			},
		},
	})
	session := spokeClient(t, ts.URL)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "search_web",
		Arguments: map[string]any{
			"query": "streaming guide",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %+v", result.Content)
	}

	text := extractText(result)
	var resp searchWebResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(resp.Results))
	}
	if resp.Results[0].Title != "Docs" {
		t.Fatalf("expected title 'Docs', got %q", resp.Results[0].Title)
	}
}

type fakeOrchestrator struct {
	result       chat.OrchestratorResult
	err          error
	lastTenantID string
}

func (f *fakeOrchestrator) Run(ctx context.Context, messages []llm.Message, _ chat.TokenStreamer) (chat.OrchestratorResult, error) {
	f.lastTenantID = skipper.GetTenantID(ctx)
	if f.err != nil {
		return chat.OrchestratorResult{}, f.err
	}
	return f.result, nil
}

func TestSpoke_AskConsultant(t *testing.T) {
	orch := &fakeOrchestrator{
		result: chat.OrchestratorResult{
			Content:    "SRT uses AES-128 encryption by default.",
			Confidence: chat.ConfidenceVerified,
			Sources: []chat.Source{
				{Title: "SRT Docs", URL: "https://srt.example.com/encryption", Type: "knowledge"},
			},
			ToolCalls: []chat.ToolCallRecord{
				{Name: "search_knowledge"},
			},
		},
	}

	ts := spokeTestServer(t, Config{Orchestrator: orch, Admission: &metering.Admission{
		Verification: standing{}, Mailbox: standing{}, RateLimiter: metering.NewRateLimiter(1, nil),
	}})
	session := spokeClient(t, ts.URL)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ask_consultant",
		Arguments: map[string]any{
			"tenant_id": "tenant-a",
			"question":  "How does SRT encryption work?",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error: %+v", result.Content)
	}

	text := extractText(result)
	var resp askConsultantResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp.Confidence != "verified" {
		t.Fatalf("expected confidence 'verified', got %q", resp.Confidence)
	}
	if len(resp.Sources) != 1 || resp.Sources[0].Title != "SRT Docs" {
		t.Fatalf("unexpected sources: %+v", resp.Sources)
	}
	if len(resp.ToolsUsed) != 1 || resp.ToolsUsed[0] != "search_knowledge" {
		t.Fatalf("unexpected tools_used: %+v", resp.ToolsUsed)
	}
	if resp.Answer == "" {
		t.Fatal("expected non-empty answer")
	}
	if orch.lastTenantID != "tenant-a" {
		t.Fatalf("expected tenant context 'tenant-a', got %q", orch.lastTenantID)
	}

	orch.lastTenantID = ""
	result, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ask_consultant", Arguments: map[string]any{"tenant_id": "tenant-a", "question": "And again?"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !result.IsError || !strings.Contains(extractText(result), "used its assistant requests") || orch.lastTenantID != "" {
		t.Fatalf("question past the hourly budget: error=%v text=%q ran for %q", result.IsError, extractText(result), orch.lastTenantID)
	}
}

// standing is a tenant verified by a payment.
type standing struct{}

func (standing) GetTenantAdmissionStatus(context.Context, string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return &purserpb.GetTenantAdmissionStatusResponse{}, nil
}

func (standing) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return &commodorepb.GetTenantPrimaryUserResponse{}, nil
}

func TestSpoke_AskConsultant_NoOrchestrator(t *testing.T) {
	ts := spokeTestServer(t, Config{})
	session := spokeClient(t, ts.URL)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ask_consultant",
		Arguments: map[string]any{
			"tenant_id": "tenant-a",
			"question":  "test",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected error when orchestrator is nil")
	}
}

func extractText(result *mcp.CallToolResult) string {
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}
