package mcpspoke

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"frameworks/api_consultant/internal/chat"
	"frameworks/api_consultant/internal/knowledge"
	"frameworks/api_consultant/internal/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/llm"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/search"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"frameworks/api_consultant/internal/metering"

	"google.golang.org/grpc/status"
)

// KnowledgeSearcher queries the knowledge store.
type KnowledgeSearcher interface {
	Search(ctx context.Context, tenantID string, embedding []float32, limit int) ([]knowledge.Chunk, error)
	HybridSearch(ctx context.Context, tenantID string, embedding []float32, query string, limit int) ([]knowledge.Chunk, error)
}

// KnowledgeEmbedder generates query embeddings for knowledge search.
type KnowledgeEmbedder interface {
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// SearchProvider runs web searches.
type SearchProvider interface {
	Search(ctx context.Context, query string, opts search.SearchOptions) ([]search.Result, error)
}

// ConsultantOrchestrator runs a question through the full Skipper pipeline
// (pre-retrieval, query rewriting, HyDE, multi-round tool loop, confidence tagging).
type ConsultantOrchestrator interface {
	Run(ctx context.Context, messages []llm.Message, streamer chat.TokenStreamer) (chat.OrchestratorResult, error)
}

const (
	defaultGlobalTenantID = "00000000-0000-0000-0000-000000000001"
	defaultSearchLimit    = 5
	maxSpokeSearchLimit   = 20
)

// Config configures the Skipper spoke MCP server.
type Config struct {
	// Admission refuses ask_consultant for a tenant without standing or past
	// its hourly budget.
	Admission      *metering.Admission
	Knowledge      KnowledgeSearcher
	Embedder       KnowledgeEmbedder
	Reranker       *knowledge.Reranker
	SearchProvider SearchProvider
	Orchestrator   ConsultantOrchestrator
	Logger         logging.Logger
	GlobalTenantID string
	SearchLimit    int
	// Addresses are the deployment's own addresses named in the consultant's
	// system prompt.
	Addresses chat.AddressSource
}

// NewServer creates an MCP server exposing Skipper's specialist tools
// (search_knowledge, search_web) for the Gateway hub to proxy.
func NewServer(cfg Config) *mcp.Server {
	if cfg.GlobalTenantID == "" {
		cfg.GlobalTenantID = defaultGlobalTenantID
	}
	if cfg.SearchLimit <= 0 {
		cfg.SearchLimit = defaultSearchLimit
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "skipper-spoke",
		Version: version.Version,
	}, nil)

	registerSearchKnowledge(srv, cfg)
	registerSearchWeb(srv, cfg)
	registerAskConsultant(srv, cfg)

	return srv
}

// --- search_knowledge ---

type searchKnowledgeInput struct {
	TenantID    string `json:"tenant_id" jsonschema:"Tenant ID for scoping the search"`
	Query       string `json:"query" jsonschema:"Search query to run against the knowledge base"`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum number of results to return (default 8)"`
	TenantScope string `json:"tenant_scope,omitempty" jsonschema:"Scope to search: tenant, global, or all (default tenant)"`
}

type searchKnowledgeResult struct {
	Title          string  `json:"title"`
	URL            string  `json:"url"`
	SourceType     string  `json:"source_type,omitempty"`
	SectionHeading string  `json:"section_heading,omitempty"`
	Snippet        string  `json:"snippet,omitempty"`
	Similarity     float64 `json:"similarity,omitempty"`
}

type searchKnowledgeResponse struct {
	Query   string                  `json:"query"`
	Results []searchKnowledgeResult `json:"results"`
}

func registerSearchKnowledge(srv *mcp.Server, cfg Config) {
	addSpokeTool(srv,
		&mcp.Tool{
			Name:        "search_knowledge",
			Description: "Search the Skipper knowledge base for platform-specific guidance and verified docs.",
		},
		func(ctx context.Context, _ *mcp.CallToolRequest, args searchKnowledgeInput) (*mcp.CallToolResult, any, error) {
			return handleSearchKnowledge(ctx, args, cfg)
		},
	)
}

func handleSearchKnowledge(ctx context.Context, args searchKnowledgeInput, cfg Config) (*mcp.CallToolResult, any, error) {
	if cfg.Knowledge == nil || cfg.Embedder == nil {
		return spokeError("knowledge search unavailable")
	}
	if args.TenantID == "" {
		return spokeError("tenant_id is required")
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return spokeError("query is required")
	}

	limit := args.Limit
	if limit <= 0 {
		limit = cfg.SearchLimit
	}
	if limit > maxSpokeSearchLimit {
		limit = maxSpokeSearchLimit
	}

	tenantIDs := resolveKnowledgeTenants(args.TenantID, args.TenantScope, cfg.GlobalTenantID)
	embedding, err := cfg.Embedder.EmbedQuery(ctx, query)
	if err != nil {
		if cfg.Logger != nil {
			cfg.Logger.WithError(err).WithField("query", query).Warn("spoke embedding failed")
		}
		return spokeError(fmt.Sprintf("embedding failed: %v", err))
	}

	searchStart := time.Now()
	fetchLimit := limit * 3
	var chunks []knowledge.Chunk
	for _, tid := range tenantIDs {
		results, err := cfg.Knowledge.HybridSearch(ctx, tid, embedding, query, fetchLimit)
		if err != nil {
			if cfg.Logger != nil {
				cfg.Logger.WithError(err).WithField("tenant_id", tid).Warn("spoke knowledge search failed")
			}
			return spokeError(fmt.Sprintf("knowledge search failed: %v", err))
		}
		chunks = append(chunks, results...)
	}
	if cfg.Reranker != nil {
		chunks = cfg.Reranker.Rerank(ctx, query, chunks)
	} else {
		chunks = knowledge.Rerank(query, chunks)
	}
	chunks = knowledge.DeduplicateBySource(chunks, limit, 2)
	sort.Slice(chunks, func(i, j int) bool {
		return chunks[i].Similarity > chunks[j].Similarity
	})
	if len(chunks) > limit {
		chunks = chunks[:limit]
	}
	spokeSearchQueriesTotal.WithLabelValues("search_knowledge").Inc()
	spokeSearchDuration.Observe(time.Since(searchStart).Seconds())
	spokeSearchResultsCount.Observe(float64(len(chunks)))
	if cfg.Logger != nil {
		cfg.Logger.WithField("query", query).WithField("results", len(chunks)).Debug("spoke knowledge search")
	}

	results := make([]searchKnowledgeResult, 0, len(chunks))
	for _, chunk := range chunks {
		title := strings.TrimSpace(chunk.SourceTitle)
		if title == "" {
			title = chunk.SourceURL
		}
		results = append(results, searchKnowledgeResult{
			Title:          title,
			URL:            chunk.SourceURL,
			SourceType:     chunk.SourceType,
			SectionHeading: extractSectionHeading(chunk.Text),
			Snippet:        chunk.Text,
			Similarity:     chunk.Similarity,
		})
	}

	resp := searchKnowledgeResponse{Query: query, Results: results}
	return spokeSuccess(resp)
}

func resolveKnowledgeTenants(tenantID, scope, globalTenantID string) []string {
	scope = strings.ToLower(strings.TrimSpace(scope))
	switch scope {
	case "global":
		return []string{globalTenantID}
	case "all":
		return []string{tenantID, globalTenantID}
	case "tenant":
		return []string{tenantID}
	default: // "all" or empty — match documented default
		return []string{tenantID, globalTenantID}
	}
}

// --- search_web ---

type searchWebInput struct {
	Query       string `json:"query" jsonschema:"Search query to run against the web"`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum number of results to return (default 8)"`
	SearchDepth string `json:"search_depth,omitempty" jsonschema:"Search depth: basic or advanced (default basic)"`
}

type searchWebResult struct {
	Title   string  `json:"title"`
	URL     string  `json:"url"`
	Snippet string  `json:"snippet,omitempty"`
	Score   float64 `json:"score,omitempty"`
}

type searchWebResponse struct {
	Query   string            `json:"query"`
	Results []searchWebResult `json:"results"`
}

func registerSearchWeb(srv *mcp.Server, cfg Config) {
	addSpokeTool(srv,
		&mcp.Tool{
			Name:        "search_web",
			Description: "Search the public web for documentation or references when the knowledge base is insufficient.",
		},
		func(ctx context.Context, _ *mcp.CallToolRequest, args searchWebInput) (*mcp.CallToolResult, any, error) {
			return handleSearchWeb(ctx, args, cfg)
		},
	)
}

func handleSearchWeb(ctx context.Context, args searchWebInput, cfg Config) (*mcp.CallToolResult, any, error) {
	if cfg.SearchProvider == nil {
		return spokeError("search provider unavailable")
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return spokeError("query is required")
	}

	limit := args.Limit
	if limit <= 0 {
		limit = cfg.SearchLimit
	}
	if limit > maxSpokeSearchLimit {
		limit = maxSpokeSearchLimit
	}
	depth := strings.TrimSpace(args.SearchDepth)
	if depth == "" {
		depth = "basic"
	}

	searchStart := time.Now()
	results, err := cfg.SearchProvider.Search(ctx, query, search.SearchOptions{
		Limit:       limit,
		SearchDepth: depth,
	})
	if err != nil {
		if cfg.Logger != nil {
			cfg.Logger.WithError(err).WithField("query", query).Warn("spoke web search failed")
		}
		return spokeError(fmt.Sprintf("web search failed: %v", err))
	}
	spokeSearchQueriesTotal.WithLabelValues("search_web").Inc()
	spokeSearchDuration.Observe(time.Since(searchStart).Seconds())
	spokeSearchResultsCount.Observe(float64(len(results)))
	if cfg.Logger != nil {
		cfg.Logger.WithField("query", query).WithField("results", len(results)).Debug("spoke web search")
	}

	mapped := make([]searchWebResult, 0, len(results))
	for _, r := range results {
		title := strings.TrimSpace(r.Title)
		if title == "" {
			title = r.URL
		}
		mapped = append(mapped, searchWebResult{
			Title:   title,
			URL:     strings.TrimSpace(r.URL),
			Snippet: truncate(r.Content, 320),
			Score:   r.Score,
		})
	}

	resp := searchWebResponse{Query: query, Results: mapped}
	return spokeSuccess(resp)
}

// --- ask_consultant ---

type askConsultantInput struct {
	TenantID string `json:"tenant_id" jsonschema:"Tenant ID (injected by Gateway)"`
	Question string `json:"question" jsonschema:"Question for the AI video streaming consultant"`
	Mode     string `json:"mode,omitempty" jsonschema:"Set to docs for read-only mode (default full)"`
}

type askConsultantSource struct {
	Title string `json:"title"`
	URL   string `json:"url"`
	Type  string `json:"type"`
}

type askConsultantBlock struct {
	Content    string                `json:"content"`
	Confidence string                `json:"confidence"`
	Sources    []askConsultantSource `json:"sources"`
}

type askConsultantResponse struct {
	Answer     string                `json:"answer"`
	Confidence string                `json:"confidence"`
	Sources    []askConsultantSource `json:"sources"`
	ToolsUsed  []string              `json:"tools_used"`
	Blocks     []askConsultantBlock  `json:"blocks,omitempty"`
}

// discardStreamer is a TokenStreamer that discards all tokens.
// MCP tools return complete results, so streaming is unnecessary.
type discardStreamer struct{}

func (discardStreamer) SendToken(string) error { return nil }

func registerAskConsultant(srv *mcp.Server, cfg Config) {
	addSpokeTool(srv,
		&mcp.Tool{
			Name:        "ask_consultant",
			Description: "Ask the AI video streaming consultant a question. Runs the full Skipper pipeline (knowledge retrieval, web search, reasoning) and returns an answer with confidence tagging and source citations.",
		},
		func(ctx context.Context, _ *mcp.CallToolRequest, args askConsultantInput) (*mcp.CallToolResult, any, error) {
			return handleAskConsultant(ctx, args, cfg)
		},
	)
}

func handleAskConsultant(ctx context.Context, args askConsultantInput, cfg Config) (*mcp.CallToolResult, any, error) {
	if cfg.Orchestrator == nil {
		return spokeError("consultant unavailable")
	}
	if args.TenantID == "" {
		return spokeError("tenant_id is required")
	}
	question := strings.TrimSpace(args.Question)
	if question == "" {
		return spokeError("question is required")
	}
	if err := cfg.Admission.Admit(args.TenantID, question); err != nil {
		return spokeError(status.Convert(err).Message())
	}

	// Set tenant context so the orchestrator scopes knowledge search
	// and Gateway tool calls to the correct tenant.
	ctx = skipper.WithTenantID(ctx, args.TenantID)

	// Enforce tool gating via context mode. The spoke path is for external
	// agents — restrict to read + diagnostic tools (no mutations). Docs mode
	// restricts further to read-only.
	systemContent := cfg.Addresses.SystemPrompt()
	if strings.EqualFold(strings.TrimSpace(args.Mode), "docs") {
		ctx = skipper.WithMode(ctx, "docs")
		systemContent += chat.DocsSystemPromptSuffix
	} else {
		ctx = skipper.WithMode(ctx, "spoke")
	}

	messages := []llm.Message{
		{Role: "system", Content: systemContent},
		{Role: "user", Content: question},
	}

	result, err := cfg.Orchestrator.Run(ctx, messages, discardStreamer{})
	if err != nil {
		if cfg.Logger != nil {
			cfg.Logger.WithError(err).WithField("question", question).Warn("ask_consultant failed")
		}
		return spokeError(fmt.Sprintf("consultant error: %v", err))
	}

	sources := make([]askConsultantSource, 0, len(result.Sources))
	for _, s := range result.Sources {
		sources = append(sources, askConsultantSource{
			Title: s.Title,
			URL:   s.URL,
			Type:  string(s.Type),
		})
	}
	toolsUsed := make([]string, 0, len(result.ToolCalls))
	seen := make(map[string]bool)
	for _, tc := range result.ToolCalls {
		if !seen[tc.Name] {
			toolsUsed = append(toolsUsed, tc.Name)
			seen[tc.Name] = true
		}
	}

	resp := askConsultantResponse{
		Answer:     result.Content,
		Confidence: string(result.Confidence),
		Sources:    sources,
		ToolsUsed:  toolsUsed,
	}
	if len(result.Blocks) > 1 {
		resp.Blocks = make([]askConsultantBlock, 0, len(result.Blocks))
		for _, b := range result.Blocks {
			block := askConsultantBlock{
				Content:    b.Content,
				Confidence: string(b.Confidence),
			}
			for _, s := range b.Sources {
				block.Sources = append(block.Sources, askConsultantSource{
					Title: s.Title, URL: s.URL, Type: string(s.Type),
				})
			}
			resp.Blocks = append(resp.Blocks, block)
		}
	}
	spokeSearchQueriesTotal.WithLabelValues("ask_consultant").Inc()
	return spokeSuccess(resp)
}

// --- helpers ---

func spokeError(message string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: message}},
		IsError: true,
	}, nil, nil
}

func spokeSuccess(result any) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{}, result, nil
}

func addSpokeTool[In, Out any](server *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, Out]) {
	readOnly := true
	destructive := false
	openWorld := tool.Name == "search_web" || tool.Name == "ask_consultant"
	tool.Title = map[string]string{
		"search_knowledge": "Search Knowledge",
		"search_web":       "Search Web",
		"ask_consultant":   "Ask Consultant",
	}[tool.Name]
	if tool.Title == "" {
		panic(fmt.Sprintf("spoke tool %q has no policy", tool.Name))
	}
	tool.Annotations = &mcp.ToolAnnotations{
		DestructiveHint: &destructive,
		IdempotentHint:  true,
		OpenWorldHint:   &openWorld,
		ReadOnlyHint:    readOnly,
	}
	schema, err := jsonschema.For[In](&jsonschema.ForOptions{})
	if err != nil {
		panic(fmt.Sprintf("spoke tool %q input schema: %v", tool.Name, err))
	}
	if schema.Type == "object" && schema.AdditionalProperties == nil {
		schema.AdditionalProperties = &jsonschema.Schema{Not: &jsonschema.Schema{}}
	}
	for _, name := range schema.Required {
		property := schema.Properties[name]
		if property != nil && property.Type == "string" && property.MinLength == nil {
			property.MinLength = new(int)
			*property.MinLength = 1
		}
	}
	for property, values := range map[string]map[string][]any{
		"search_knowledge": {"tenant_scope": {"tenant", "global", "all"}},
		"search_web":       {"search_depth": {"basic", "advanced"}},
		"ask_consultant":   {"mode": {"full", "docs"}},
	}[tool.Name] {
		if propertySchema, ok := schema.Properties[property]; ok {
			propertySchema.Enum = values
		}
	}
	if tool.Name == "search_knowledge" || tool.Name == "search_web" {
		if limit, ok := schema.Properties["limit"]; ok {
			minimum := float64(1)
			limit.Minimum = &minimum
		}
	}
	tool.InputSchema = schema
	mcp.AddTool(server, tool, handler)
}

func extractSectionHeading(text string) string {
	for _, line := range strings.SplitN(text, "\n", 5) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			return strings.TrimSpace(strings.TrimLeft(line, "#"))
		}
	}
	return ""
}

func truncate(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}
