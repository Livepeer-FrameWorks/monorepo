package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"frameworks/api_consultant/internal/knowledge"
	"frameworks/api_consultant/internal/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/llm"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/search"
)

type fakeKnowledgeStore struct {
	results   map[string][]knowledge.Chunk
	errTenant string
	calls     []string
}

func (f *fakeKnowledgeStore) Search(ctx context.Context, tenantID string, _ []float32, _ int) ([]knowledge.Chunk, error) {
	return f.HybridSearch(ctx, tenantID, nil, "", 0)
}

func (f *fakeKnowledgeStore) HybridSearch(_ context.Context, tenantID string, _ []float32, _ string, _ int) ([]knowledge.Chunk, error) {
	f.calls = append(f.calls, tenantID)
	if tenantID == f.errTenant {
		return nil, context.DeadlineExceeded
	}
	return f.results[tenantID], nil
}

type fakeQueryEmbedder struct {
	calls int
}

func (f *fakeQueryEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	f.calls++
	return []float32{0.1, 0.2}, nil
}

func TestSearchKnowledgeFallsBackOnTenantFailure(t *testing.T) {
	store := &fakeKnowledgeStore{
		errTenant: "tenant-a",
		results: map[string][]knowledge.Chunk{
			"global": {
				{
					SourceURL:   "https://docs.example.com",
					SourceTitle: "Global Docs",
					Text:        "Latency tuning guide",
					Similarity:  0.98,
				},
			},
		},
	}
	embedder := &fakeQueryEmbedder{}

	orchestrator := &Orchestrator{
		knowledge:      store,
		embedder:       embedder,
		searchLimit:    2,
		globalTenantID: "global",
	}

	ctx := skipper.WithTenantID(context.Background(), "tenant-a")
	outcome, err := orchestrator.searchKnowledge(ctx, `{"query":"latency","tenant_scope":"all"}`)
	if err != nil {
		t.Fatalf("expected fallback success, got error: %v", err)
	}
	if embedder.calls != 1 {
		t.Fatalf("expected embedder called once, got %d", embedder.calls)
	}
	if len(outcome.Sources) != 1 || outcome.Sources[0].URL != "https://docs.example.com" {
		t.Fatalf("expected global source, got %+v", outcome.Sources)
	}
	if !strings.Contains(outcome.Content, "Knowledge base results") {
		t.Fatalf("expected knowledge context, got %q", outcome.Content)
	}
}

type countingGateway struct {
	tools []llm.Tool
	calls int
}

func (g *countingGateway) AvailableTools() []llm.Tool { return g.tools }
func (g *countingGateway) HasTool(name string) bool {
	for _, tool := range g.tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}
func (g *countingGateway) CallTool(_ context.Context, _ string, _ json.RawMessage) (string, error) {
	g.calls++
	return "called", nil
}

func TestOrchestratorOffersGatewayToolsDiscoveredAfterStartup(t *testing.T) {
	gateway := &countingGateway{}
	orchestrator := NewOrchestrator(OrchestratorConfig{Gateway: gateway})

	gateway.tools = []llm.Tool{{Name: "diagnose_rebuffering"}}

	offered := map[string]bool{}
	for _, tool := range orchestrator.toolsForContext(context.Background()) {
		offered[tool.Name] = true
	}
	if !offered["diagnose_rebuffering"] || !offered["search_knowledge"] {
		t.Fatalf("expected the local tools and the Gateway tool found after startup, got %v", offered)
	}
	inventory := orchestrator.buildMCPToolInventory(context.Background(), false)
	if len(inventory.GatewayTools) != 1 || inventory.GatewayTools[0].Name != "diagnose_rebuffering" {
		t.Fatalf("expected the tool inventory to list the Gateway tool found after startup, got %#v", inventory.GatewayTools)
	}
}

func TestDocsModeBlocksMutatingToolExecution(t *testing.T) {
	gateway := &countingGateway{
		tools: []llm.Tool{
			{Name: "delete_stream"},
		},
	}
	orchestrator := &Orchestrator{gateway: gateway}

	ctx := skipper.WithMode(context.Background(), "docs")
	outcome, err := orchestrator.executeTool(ctx, llm.ToolCall{
		Name:      "delete_stream",
		Arguments: "{}",
	})
	if err != nil {
		t.Fatalf("executeTool: %v", err)
	}
	if gateway.calls != 0 {
		t.Fatalf("expected gateway to be skipped, got %d calls", gateway.calls)
	}
	if !strings.Contains(outcome.Content, "not available in documentation mode") {
		t.Fatalf("expected docs mode denial message, got %q", outcome.Content)
	}
}

func hasTool(tools []llm.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func TestMergeToolCalls_DeduplicatesByID(t *testing.T) {
	existing := []llm.ToolCall{
		{ID: "call-1", Name: "search_knowledge", Arguments: `{"query":"stream `},
	}
	incoming := []llm.ToolCall{
		{ID: "call-1", Name: "search_knowledge", Arguments: `{"query":"stream latency"}`},
	}

	result := mergeToolCalls(existing, incoming)
	if len(result) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(result))
	}
	if result[0].Arguments != `{"query":"stream latency"}` {
		t.Fatalf("expected merged arguments, got %q", result[0].Arguments)
	}
}

func TestMergeToolCalls_PreservesOrderWithOutOfOrderChunks(t *testing.T) {
	existing := []llm.ToolCall{
		{ID: "call-2", Name: "get_stream", Arguments: `{"stream_id":"a"`},
	}
	incoming := []llm.ToolCall{
		{ID: "call-1", Name: "search_knowledge", Arguments: `{"query":"srt"}`},
		{ID: "call-2", Name: "get_stream", Arguments: `{"stream_id":"a","tenant_id":"t"}`},
	}

	result := mergeToolCalls(existing, incoming)
	if len(result) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(result))
	}
	if result[0].ID != "call-2" || result[1].ID != "call-1" {
		t.Fatalf("expected order preserved by first-seen ID, got %q then %q", result[0].ID, result[1].ID)
	}
	if result[0].Arguments != `{"stream_id":"a","tenant_id":"t"}` {
		t.Fatalf("expected merged arguments for call-2, got %q", result[0].Arguments)
	}
}

func TestParseSourcesBlockKeepsNonURLSourcesAsText(t *testing.T) {
	sources := parseSourcesBlock(`
- Docs — https://docs.example.com/skipper
- Intranet — http://internal.example.com/runbook
- General knowledge — geen specifieke bron nodig voor deze grappige vraag
- Relative — /docs/skipper
- Unsupported — ftp://example.com/file
`)

	if len(sources) != 5 {
		t.Fatalf("expected 5 sources, got %d: %#v", len(sources), sources)
	}
	if sources[0].Title != "Docs" || sources[0].URL != "https://docs.example.com/skipper" {
		t.Fatalf("unexpected first source: %#v", sources[0])
	}
	if sources[1].Title != "Intranet" || sources[1].URL != "http://internal.example.com/runbook" {
		t.Fatalf("unexpected second source: %#v", sources[1])
	}
	if sources[2].Title != "General knowledge — geen specifieke bron nodig voor deze grappige vraag" || sources[2].URL != "" {
		t.Fatalf("expected non-URL source to be preserved as text, got %#v", sources[2])
	}
}

func TestParseDiagnosticMetrics(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    map[string]float64
	}{
		{
			name:    "top-level keys",
			content: `{"avg_buffer_health":2.5,"avg_fps":28}`,
			want:    map[string]float64{"avg_buffer_health": 2.5, "avg_fps": 28},
		},
		{
			name:    "unknown fps is omitted",
			content: `{"avg_buffer_health":2.5,"avg_fps":0}`,
			want:    map[string]float64{"avg_buffer_health": 2.5},
		},
		{
			name:    "nested metrics object (gateway DiagnosticResult)",
			content: `{"status":"warning","metrics":{"avg_buffer_health":0.6,"avg_packet_loss_rate":0.03,"avg_bandwidth_out_bps":5000000},"analysis":"Buffer health degraded."}`,
			want: map[string]float64{
				"avg_buffer_health": 0.6,
				"avg_packet_loss":   0.03,
				"avg_bandwidth_out": 5000000,
			},
		},
		{
			name:    "mixed: top-level and nested",
			content: `{"bitrate":5000000,"metrics":{"avg_buffer_health":2.0}}`,
			want: map[string]float64{
				"avg_bitrate":       5000000,
				"avg_buffer_health": 2.0,
			},
		},
		{
			name:    "invalid JSON",
			content: `not json at all`,
			want:    map[string]float64{},
		},
		{
			name:    "correlator-relevant metrics (issue count, bandwidth, sessions)",
			content: `{"metrics":{"issue_count":5,"avg_bandwidth_out_bps":8000000,"total_issues":3,"avg_bitrate_kbps":4500,"avg_fps":29}}`,
			want: map[string]float64{
				"total_issue_count": 5,
				"avg_bandwidth_out": 8000000,
				"avg_bitrate":       4500,
				"avg_fps":           29,
			},
		},
		{
			name:    "no known metrics",
			content: `{"status":"ok","analysis":"all good"}`,
			want:    map[string]float64{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseDiagnosticMetrics(tt.content)
			for k, wantV := range tt.want {
				gotV, ok := got[k]
				if !ok {
					t.Errorf("missing key %q", k)
					continue
				}
				if gotV != wantV {
					t.Errorf("%s = %v, want %v", k, gotV, wantV)
				}
			}
			for k := range got {
				if _, ok := tt.want[k]; !ok {
					t.Errorf("unexpected key %q = %v", k, got[k])
				}
			}
		})
	}
}

func TestModeAllowsTool(t *testing.T) {
	o := &Orchestrator{}

	tests := []struct {
		mode    string
		tool    string
		allowed bool
	}{
		// docs mode: allowlist-based
		{"docs", "search_knowledge", true},
		{"docs", "search_web", true},
		{"docs", "execute_query", true},
		{"docs", "search_support_history", true},
		{"docs", "list_support_conversations", true},
		{"docs", "diagnose_rebuffering", true},
		{"docs", "get_vod_asset", true},
		{"docs", "list_vod_assets", true},
		{"docs", "get_vod_upload_status", true},
		{"docs", "get_stream_ingest", true},
		{"docs", "get_dvr_recording", true},
		{"docs", "list_stream_recordings", true},
		{"docs", "list_stream_clips", true},
		{"docs", "list_incidents", true},
		{"docs", "get_incident", true},
		{"docs", "resolve_incident", false},
		{"docs", "create_stream", false},
		{"docs", "delete_vod_asset", false},
		{"docs", "delete_stream", false},
		{"docs", "start_dvr", false},

		// spoke mode: blocklist-based (mutations blocked)
		{"spoke", "search_knowledge", true},
		{"spoke", "search_web", true},
		{"spoke", "diagnose_rebuffering", true},
		{"spoke", "get_stream", true},
		{"spoke", "get_vod_asset", true},
		{"spoke", "list_vod_assets", true},
		{"spoke", "execute_query", true},
		{"spoke", "create_stream", false},
		{"spoke", "delete_stream", false},
		{"spoke", "update_stream", false},
		{"spoke", "refresh_stream_key", false},
		{"spoke", "disconnect_ingest", false},
		{"spoke", "create_clip", false},
		{"spoke", "delete_clip", false},
		{"spoke", "start_dvr", false},
		{"spoke", "stop_dvr", false},
		{"spoke", "create_vod_upload", false},
		{"spoke", "complete_vod_upload", false},
		{"spoke", "abort_vod_upload", false},
		{"spoke", "delete_vod_asset", false},
		{"spoke", "topup_balance", false},
		{"spoke", "submit_payment", false},
		{"spoke", "update_billing_details", false},

		// heartbeat mode: only search_knowledge
		{"heartbeat", "search_knowledge", true},
		{"heartbeat", "search_web", false},
		{"heartbeat", "create_stream", false},

		// default (empty): everything allowed
		{"", "create_stream", true},
		{"", "search_knowledge", true},
		{"", "get_vod_asset", true},
	}
	for _, tt := range tests {
		name := tt.mode + "/" + tt.tool
		if tt.mode == "" {
			name = "default/" + tt.tool
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if tt.mode != "" {
				ctx = skipper.WithMode(ctx, tt.mode)
			}
			got := o.modeAllowsTool(ctx, tt.tool)
			if got != tt.allowed {
				t.Errorf("modeAllowsTool(%q, %q) = %v, want %v", tt.mode, tt.tool, got, tt.allowed)
			}
		})
	}
}

func TestIsMutationQuery(t *testing.T) {
	tests := []struct {
		name string
		args string
		want bool
	}{
		{"mutation keyword", `{"query":"mutation { createStream(input: {}) { id } }"}`, true},
		{"mutation uppercase", `{"query":"MUTATION { foo }"}`, true},
		{"mutation with whitespace", `{"query":"  mutation { bar }"}`, true},
		{"comment then mutation", `{"query":"# bypass\nmutation { createStream { id } }"}`, true},
		{"multiple comments then mutation", `{"query":"# line1\n# line2\nmutation { foo }"}`, true},
		{"blank lines then mutation", `{"query":"\n\n  # note\n  mutation { bar }"}`, true},
		{"plain query (implicit)", `{"query":"{ streams { id } }"}`, false},
		{"query keyword", `{"query":"query { streams { id } }"}`, false},
		{"comment only", `{"query":"# just a comment"}`, false},
		{"query then trailing comment", `{"query":"query { streams { id } }\n# trailing"}`, false},
		{"empty query", `{"query":""}`, false},
		{"missing query field", `{"limit":10}`, false},
		{"invalid JSON", `not json`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isMutationQuery(tt.args)
			if got != tt.want {
				t.Errorf("isMutationQuery(%q) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestExecuteQueryMutationBlocked(t *testing.T) {
	gateway := &countingGateway{
		tools: []llm.Tool{{Name: "execute_query"}},
	}
	o := &Orchestrator{gateway: gateway}

	mutationArgs := `{"query":"mutation { createStream(input: {}) { id } }"}`
	queryArgs := `{"query":"{ streams { id } }"}`

	// Docs mode: mutation blocked
	ctx := skipper.WithMode(context.Background(), "docs")
	outcome, err := o.callGatewayTool(ctx, llm.ToolCall{Name: "execute_query", Arguments: mutationArgs})
	if err != nil {
		t.Fatalf("callGatewayTool: %v", err)
	}
	if gateway.calls != 0 {
		t.Fatal("expected mutation to be blocked, but gateway was called")
	}
	if !strings.Contains(outcome.Content, "Mutations are not allowed") {
		t.Fatalf("expected mutation block message, got %q", outcome.Content)
	}

	// Docs mode: read query passes through
	outcome, err = o.callGatewayTool(ctx, llm.ToolCall{Name: "execute_query", Arguments: queryArgs})
	if err != nil {
		t.Fatalf("callGatewayTool: %v", err)
	}
	if gateway.calls != 1 {
		t.Fatalf("expected query to pass through, gateway calls = %d", gateway.calls)
	}

	// Spoke mode: mutation blocked
	gateway.calls = 0
	ctx = skipper.WithMode(context.Background(), "spoke")
	outcome, err = o.callGatewayTool(ctx, llm.ToolCall{Name: "execute_query", Arguments: mutationArgs})
	if err != nil {
		t.Fatalf("callGatewayTool: %v", err)
	}
	if gateway.calls != 0 {
		t.Fatal("expected mutation blocked in spoke mode")
	}
	if !strings.Contains(outcome.Content, "Mutations are not allowed") {
		t.Fatalf("expected mutation block message, got %q", outcome.Content)
	}

	// Default mode: mutation passes through
	gateway.calls = 0
	ctx = context.Background()
	_, err = o.callGatewayTool(ctx, llm.ToolCall{Name: "execute_query", Arguments: mutationArgs})
	if err != nil {
		t.Fatalf("callGatewayTool: %v", err)
	}
	if gateway.calls != 1 {
		t.Fatalf("expected mutation to pass in default mode, gateway calls = %d", gateway.calls)
	}
}

func TestResolveKnowledgeTenants(t *testing.T) {
	o := &Orchestrator{globalTenantID: "global-1"}

	tests := []struct {
		name     string
		tenantID string
		scope    string
		want     []string
	}{
		{"empty scope returns all", "t-1", "", []string{"t-1", "global-1"}},
		{"all scope", "t-1", "all", []string{"t-1", "global-1"}},
		{"tenant scope", "t-1", "tenant", []string{"t-1"}},
		{"global scope", "t-1", "global", []string{"global-1"}},
		{"empty scope no tenant", "", "", []string{"global-1"}},
		{"tenant scope no tenant", "", "tenant", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.tenantID != "" {
				ctx = skipper.WithTenantID(ctx, tt.tenantID)
			}
			got := o.resolveKnowledgeTenants(ctx, tt.scope)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestSearchLimitCap(t *testing.T) {
	tests := []struct {
		name     string
		input    int
		defLimit int
		want     int
	}{
		{"zero uses default", 0, 8, 8},
		{"negative uses default", -5, 8, 8},
		{"within limit", 5, 8, 5},
		{"at max", 20, 8, 20},
		{"exceeds max", 100, 8, 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := NewSearchWebTool(nil)
			tool.SetSearchLimit(tt.defLimit)

			limit := tt.input
			if limit <= 0 {
				limit = tool.searchLimit
			}
			if limit > maxSearchLimit {
				limit = maxSearchLimit
			}
			if limit != tt.want {
				t.Errorf("limit = %d, want %d", limit, tt.want)
			}
		})
	}
}

type recordingSearchProviderWithOptions struct {
	queries []string
	options []search.SearchOptions
}

func (p *recordingSearchProviderWithOptions) Search(_ context.Context, query string, opts search.SearchOptions) ([]search.Result, error) {
	p.queries = append(p.queries, query)
	p.options = append(p.options, opts)
	return []search.Result{
		{Title: "Result", URL: "https://example.com", Content: "content", Score: 0.9},
	}, nil
}

func TestSearchWebTool_InvalidArgumentsReturnParseError(t *testing.T) {
	provider := &recordingSearchProvider{}
	orchestrator := &Orchestrator{
		searchWeb: NewSearchWebTool(provider),
		queryRewriter: NewQueryRewriter(&fakeProvider{
			sequences: [][]llm.Chunk{{{Content: "rewritten query"}}},
		}),
	}

	_, err := orchestrator.searchWebTool(context.Background(), `{"query":`)
	if err == nil || !strings.Contains(err.Error(), "parse search_web arguments") {
		t.Fatalf("expected parse error, got %v", err)
	}
	if len(provider.queries) != 0 {
		t.Fatalf("expected search provider not called, got %v", provider.queries)
	}
}

func TestSearchWebTool_RewritesInlineInputQuery(t *testing.T) {
	provider := &recordingSearchProviderWithOptions{}
	searchTool := NewSearchWebTool(provider)

	orchestrator := &Orchestrator{
		searchWeb: searchTool,
		queryRewriter: NewQueryRewriter(&fakeProvider{
			sequences: [][]llm.Chunk{{{Content: "rewritten troubleshooting query"}}},
		}),
	}

	outcome, err := orchestrator.searchWebTool(context.Background(), `{"query":"original question","limit":5,"search_depth":"advanced"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(provider.queries) != 1 || provider.queries[0] != "rewritten troubleshooting query" {
		t.Fatalf("expected rewritten query, got %v", provider.queries)
	}
	if len(provider.options) != 1 {
		t.Fatalf("expected one search options call, got %d", len(provider.options))
	}
	if provider.options[0].Limit != 5 {
		t.Fatalf("expected limit=5, got %d", provider.options[0].Limit)
	}
	if provider.options[0].SearchDepth != "advanced" {
		t.Fatalf("expected search_depth advanced, got %q", provider.options[0].SearchDepth)
	}

	resp, ok := outcome.Detail.Payload.(SearchWebResponse)
	if !ok {
		t.Fatalf("unexpected payload type: %T", outcome.Detail.Payload)
	}
	if resp.Query != "rewritten troubleshooting query" {
		t.Fatalf("expected payload query rewritten, got %q", resp.Query)
	}
}

func TestVODLookupToolsAreCataloguedAsVOD(t *testing.T) {
	for _, name := range []string{"get_vod_asset", "list_vod_assets", "get_vod_upload_status"} {
		if got := mcpToolCategory(name); got != "VOD" {
			t.Errorf("mcpToolCategory(%q) = %q, want VOD", name, got)
		}
	}
}
