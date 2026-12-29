package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/api_consultant/internal/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/llm"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"

	"github.com/gin-gonic/gin"
)

const maxMessageRunes = 10000

type ChatHandler struct {
	Conversations      *ConversationStore
	Orchestrator       *Orchestrator
	LLMProvider        llm.Provider
	UsageLogger        skipper.UsageLogger
	Logger             logging.Logger
	MaxHistoryMessages int
	PromptTokenBudget  int
	// Tenants refuses a chat of a suspended tenant.
	Tenants *tenantstate.Guard
	// Addresses are the deployment's own addresses named in the system prompt.
	Addresses AddressSource

	// conversationLocks serializes concurrent requests to the same conversation.
	// For horizontal scaling, replace with pg_advisory_xact_lock.
	conversationLocks sync.Map
}

type ChatRequest struct {
	ConversationID string `json:"conversation_id,omitempty"`
	Message        string `json:"message"`
	PageURL        string `json:"pageUrl,omitempty"`
}

type citation struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type sseMetaBlock struct {
	Content    string     `json:"content"`
	Confidence string     `json:"confidence"`
	Sources    []citation `json:"sources,omitempty"`
}

type sseMeta struct {
	Type          string         `json:"type"`
	Confidence    string         `json:"confidence"`
	Citations     []citation     `json:"citations,omitempty"`
	ExternalLinks []citation     `json:"externalLinks,omitempty"`
	Details       []ToolDetail   `json:"details,omitempty"`
	Blocks        []sseMetaBlock `json:"blocks,omitempty"`
}

type sseToken struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

type sseDone struct {
	Type string `json:"type"`
}

const defaultMaxHistoryMessages = 20

func NewChatHandler(
	conversations *ConversationStore,
	orchestrator *Orchestrator,
	usageLogger skipper.UsageLogger,
	logger logging.Logger,
) *ChatHandler {
	return &ChatHandler{
		Conversations:      conversations,
		Orchestrator:       orchestrator,
		UsageLogger:        usageLogger,
		Logger:             logger,
		MaxHistoryMessages: defaultMaxHistoryMessages,
	}
}

func RegisterRoutes(router gin.IRoutes, handler *ChatHandler) {
	router.POST("/chat", handler.HandleChat)
	router.GET("/conversations", handler.HandleListConversations)
	router.GET("/conversations/:id", handler.HandleGetConversation)
	router.DELETE("/conversations/:id", handler.HandleDeleteConversation)
	router.PATCH("/conversations/:id", handler.HandleUpdateConversation)
}

func (h *ChatHandler) HandleChat(c *gin.Context) {
	startedAt := time.Now()
	if h == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "handler unavailable"})
		return
	}
	if h.Orchestrator == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "orchestrator unavailable"})
		return
	}

	var req ChatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "message is required"})
		return
	}
	if len([]rune(req.Message)) > maxMessageRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "message too long"})
		return
	}

	mode := c.Query("mode")
	if mode != "" && mode != "docs" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid mode"})
		return
	}

	tenantID := skipper.GetTenantID(c.Request.Context())
	if tenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant_id missing"})
		return
	}
	if err := requireUserOrService(c.Request.Context()); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	if err := h.Tenants.Require(c.Request.Context(), tenantID); err != nil {
		if grpcutil.IsAccountSuspended(err) {
			notice := refusal.Suspended()
			c.JSON(http.StatusForbidden, notice.AddTo(gin.H{"error": notice.Message, "code": grpcutil.AccountSuspendedReason}))
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account state is temporarily unavailable; try again"})
		return
	}
	userID := skipper.GetUserID(c.Request.Context())

	ctx := h.buildContext(c.Request.Context(), tenantID, userID)
	if mode != "" {
		ctx = skipper.WithMode(ctx, mode)
	}

	conversationID := strings.TrimSpace(req.ConversationID)
	isNewConversation := false
	if conversationID == "" {
		var err error
		conversationID, err = h.Conversations.CreateConversation(ctx, tenantID, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create conversation"})
			return
		}
		isNewConversation = true
	} else if _, err := h.Conversations.GetConversation(ctx, conversationID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
		return
	}

	lockVal, loaded := h.conversationLocks.LoadOrStore(conversationID, &sync.Mutex{})
	convMu, ok := lockVal.(*sync.Mutex)
	if !ok || convMu == nil {
		convMu = &sync.Mutex{}
		if !loaded {
			h.conversationLocks.Store(conversationID, convMu)
		}
	}
	convMu.Lock()
	defer func() {
		convMu.Unlock()
		if convMu.TryLock() {
			h.conversationLocks.Delete(conversationID)
			convMu.Unlock()
		}
	}()

	historyLimit := h.MaxHistoryMessages
	if historyLimit <= 0 {
		historyLimit = defaultMaxHistoryMessages
	}
	history, err := h.Conversations.GetRecentMessages(ctx, conversationID, historyLimit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load conversation history"})
		return
	}

	if addErr := h.Conversations.AddMessage(ctx, conversationID, "user", req.Message, "", nil, nil, nil, TokenCounts{
		Input:  estimateTokens(req.Message),
		Output: 0,
	}); addErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to persist user message"})
		return
	}

	summary := ""
	if !isNewConversation && len(history) >= summaryThreshold {
		summary, _ = h.Conversations.GetSummary(ctx, conversationID)
	}
	promptBudget := normalizePromptTokenBudget(h.PromptTokenBudget)
	messages := buildPromptMessagesWithBudget(h.Addresses.SystemPrompt(), history, req.Message, req.PageURL, mode, summary, promptBudget)
	if h.Logger != nil {
		h.Logger.WithField("conversation_id", conversationID).
			WithField("tenant_id", tenantID).
			WithField("mode", mode).
			WithField("history_messages", len(history)).
			WithField("prompt_messages", len(messages)).
			WithField("prompt_tokens", countTokensInMessages(messages)).
			WithField("prompt_token_budget", promptBudget).
			Info("Skipper chat request prepared")
	}

	streamer, err := newSSEStreamer(c.Writer)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming unavailable"})
		return
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Header("X-Conversation-ID", conversationID)
	c.Status(http.StatusOK)

	conversationsActive.Inc()
	result, err := h.Orchestrator.Run(ctx, messages, streamer)
	conversationsActive.Dec()
	if err != nil {
		h.Logger.WithError(err).Warn("Skipper orchestrator failed")
		_ = streamer.SendError("An error occurred processing your request.")
		_ = streamer.SendDone()
		h.logUsage(ctx, tenantID, userID, conversationID, startedAt, result.TokenCounts, true)
		return
	}

	if err := streamer.SendMeta(buildMeta(result)); err != nil {
		h.Logger.WithError(err).Warn("Failed to send SSE metadata")
	}
	_ = streamer.SendDone()

	sourcesJSON, _ := json.Marshal(result.Sources)
	toolData := struct {
		Calls   []ToolCallRecord `json:"calls,omitempty"`
		Details []ToolDetail     `json:"details,omitempty"`
	}{result.ToolCalls, result.Details}
	toolsJSON, _ := json.Marshal(toolData)
	var blocksJSON json.RawMessage
	if len(result.Blocks) > 1 {
		blocksJSON, _ = json.Marshal(result.Blocks)
	}
	storeCtx := context.WithoutCancel(ctx)
	if err := h.Conversations.AddMessage(storeCtx, conversationID, "assistant", result.Content, string(result.Confidence), sourcesJSON, toolsJSON, blocksJSON, result.TokenCounts); err != nil {
		h.Logger.WithError(err).Warn("Failed to store assistant response")
	}

	if isNewConversation {
		title := truncateTitle(req.Message, 60)
		if err := h.Conversations.UpdateTitle(storeCtx, conversationID, title); err != nil {
			h.Logger.WithError(err).Warn("Failed to set conversation title")
		}
	}

	h.logUsage(ctx, tenantID, userID, conversationID, startedAt, result.TokenCounts, false)

	// Generate conversation summary asynchronously when message count crosses a threshold.
	if h.LLMProvider != nil {
		go h.maybeUpdateSummary(context.WithoutCancel(ctx), conversationID)
	}
}

func (h *ChatHandler) maybeUpdateSummary(ctx context.Context, conversationID string) {
	count, err := h.Conversations.MessageCount(ctx, conversationID)
	if err != nil || count < summaryThreshold || count%summaryUpdateInterval != 0 {
		return
	}

	messages, err := h.Conversations.GetRecentMessages(ctx, conversationID, count)
	if err != nil {
		return
	}

	// Summarize all but the last 5 messages.
	cutoff := len(messages) - summaryUpdateInterval
	if cutoff <= 0 {
		return
	}

	summary, err := generateSummary(ctx, h.LLMProvider, messages[:cutoff])
	if err != nil {
		h.Logger.WithError(err).Warn("Failed to generate conversation summary")
		return
	}
	if summary == "" {
		return
	}

	if err := h.Conversations.UpdateSummary(ctx, conversationID, summary); err != nil {
		h.Logger.WithError(err).Warn("Failed to store conversation summary")
	}
}

func (h *ChatHandler) HandleListConversations(c *gin.Context) {
	tenantID := skipper.GetTenantID(c.Request.Context())
	if tenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant_id missing"})
		return
	}
	if err := requireUserOrService(c.Request.Context()); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	userID := skipper.GetUserID(c.Request.Context())
	limit := 50
	offset := 0
	if v := c.Query("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if v := c.Query("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
		}
	}
	if limit > 200 {
		limit = 200
	}
	summaries, err := h.Conversations.ListConversations(c.Request.Context(), tenantID, userID, limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list conversations"})
		return
	}
	c.JSON(http.StatusOK, summaries)
}

func (h *ChatHandler) HandleGetConversation(c *gin.Context) {
	tenantID := skipper.GetTenantID(c.Request.Context())
	if tenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant_id missing"})
		return
	}
	if err := requireUserOrService(c.Request.Context()); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	conversationID := c.Param("id")
	if conversationID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "conversation id is required"})
		return
	}
	ctx := skipper.WithTenantID(c.Request.Context(), tenantID)
	if userID := skipper.GetUserID(c.Request.Context()); userID != "" {
		ctx = skipper.WithUserID(ctx, userID)
	}
	convo, err := h.Conversations.GetConversation(ctx, conversationID)
	if errors.Is(err, ErrConversationNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
		return
	}
	if err != nil {
		h.Logger.WithError(err).WithField("conversation_id", conversationID).Error("Failed to get conversation")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load conversation"})
		return
	}
	c.JSON(http.StatusOK, convo)
}

func (h *ChatHandler) HandleDeleteConversation(c *gin.Context) {
	tenantID := skipper.GetTenantID(c.Request.Context())
	if tenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant_id missing"})
		return
	}
	if err := requireUserOrService(c.Request.Context()); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	conversationID := c.Param("id")
	if conversationID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "conversation id is required"})
		return
	}
	ctx := skipper.WithTenantID(c.Request.Context(), tenantID)
	if userID := skipper.GetUserID(c.Request.Context()); userID != "" {
		ctx = skipper.WithUserID(ctx, userID)
	}
	if err := h.Conversations.DeleteConversation(ctx, conversationID); err != nil {
		if errors.Is(err, ErrConversationNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete conversation"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *ChatHandler) HandleUpdateConversation(c *gin.Context) {
	tenantID := skipper.GetTenantID(c.Request.Context())
	if tenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant_id missing"})
		return
	}
	if err := requireUserOrService(c.Request.Context()); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	conversationID := c.Param("id")
	if conversationID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "conversation id is required"})
		return
	}

	var req struct {
		Title string `json:"title"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "title is required"})
		return
	}

	ctx := skipper.WithTenantID(c.Request.Context(), tenantID)
	if userID := skipper.GetUserID(c.Request.Context()); userID != "" {
		ctx = skipper.WithUserID(ctx, userID)
	}
	if err := h.Conversations.UpdateTitle(ctx, conversationID, req.Title); err != nil {
		if errors.Is(err, ErrConversationNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update conversation"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"title": req.Title})
}

func buildPromptMessages(history []Message, userMessage, pageURL, mode, summary string) []llm.Message {
	return buildPromptMessagesWithBudget(SystemPrompt(PublicAddresses{}), history, userMessage, pageURL, mode, summary, defaultPromptTokenBudget)
}

func buildPromptMessagesWithBudget(systemContent string, history []Message, userMessage, pageURL, mode, summary string, promptTokenBudget int) []llm.Message {
	promptTokenBudget = normalizePromptTokenBudget(promptTokenBudget)
	if mode == "docs" {
		systemContent += DocsSystemPromptSuffix
	}
	if pageURL != "" {
		if u, err := url.Parse(pageURL); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			truncated := pageURL
			if len(truncated) > 500 {
				truncated = truncated[:500]
			}
			systemContent += "\n\nThe user is currently reading the docs page: " + truncated + ". Use this context when relevant to their question."
		}
	}
	if summaryBlock := guardUntrustedContext("Summary of earlier discussion", summary, maxSummaryTokens); summaryBlock != "" {
		systemContent += "\n\n" + summaryBlock
	}
	messages := []llm.Message{
		{Role: "system", Content: systemContent},
	}

	// Filter history: keep only user and assistant messages (strip tool-role
	// messages from previous turns to save tokens).
	var filtered []Message
	for _, msg := range history {
		if msg.Role == "" || msg.Content == "" {
			continue
		}
		if msg.Role == "tool" {
			continue
		}
		filtered = append(filtered, msg)
	}

	// Token budget: trim oldest history first to fit the context window.
	userTokens := estimateTokens(userMessage)
	systemTokens := estimateTokens(systemContent)
	budget := promptTokenBudget - systemTokens - userTokens
	if budget < 0 {
		budget = 0
	}

	// Walk from newest to oldest, keeping messages that fit.
	kept := make([]Message, 0, len(filtered))
	used := 0
	for i := len(filtered) - 1; i >= 0; i-- {
		msgTokens := estimateTokens(filtered[i].Content)
		if used+msgTokens > budget {
			break
		}
		used += msgTokens
		kept = append(kept, filtered[i])
	}
	// Reverse to restore chronological order.
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}

	for _, msg := range kept {
		messages = append(messages, llm.Message{
			Role:    msg.Role,
			Content: msg.Content,
		})
	}
	messages = append(messages, llm.Message{
		Role:    "user",
		Content: userMessage,
	})
	return messages
}

func (h *ChatHandler) buildContext(ctx context.Context, tenantID, userID string) context.Context {
	ctx = skipper.WithTenantID(ctx, tenantID)
	if userID != "" {
		ctx = skipper.WithUserID(ctx, userID)
	}
	if authType := skipper.GetAuthType(ctx); authType != "" {
		ctx = skipper.WithAuthType(ctx, authType)
	}
	if token := skipper.GetJWTToken(ctx); token != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyJWTToken, token)
	}
	if token := ctxkeys.GetAPIToken(ctx); token != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyAPIToken, token)
	}
	return ctx
}

func requireUserOrService(ctx context.Context) error {
	if skipper.GetUserID(ctx) != "" {
		return nil
	}
	switch skipper.GetAuthType(ctx) {
	case "service", "admin":
		return nil
	default:
		return errors.New("user_id missing")
	}
}

func buildMeta(result OrchestratorResult) sseMeta {
	citations := make([]citation, 0)
	external := make([]citation, 0)
	for _, source := range result.Sources {
		label, sourceURL, ok := sourceCitationParts(source)
		if !ok {
			continue
		}
		item := citation{Label: label, URL: sourceURL}
		switch source.Type {
		case SourceTypeKnowledgeBase:
			citations = append(citations, item)
		case SourceTypeWeb:
			if sourceURL != "" {
				external = append(external, item)
			} else {
				citations = append(citations, item)
			}
		default:
			citations = append(citations, item)
		}
	}
	meta := sseMeta{
		Type:          "meta",
		Confidence:    string(result.Confidence),
		Citations:     citations,
		ExternalLinks: external,
		Details:       result.Details,
	}
	if len(result.Blocks) > 1 {
		meta.Blocks = make([]sseMetaBlock, 0, len(result.Blocks))
		for _, b := range result.Blocks {
			block := sseMetaBlock{
				Content:    b.Content,
				Confidence: string(b.Confidence),
			}
			for _, s := range b.Sources {
				label, sourceURL, ok := sourceCitationParts(s)
				if ok {
					block.Sources = append(block.Sources, citation{Label: label, URL: sourceURL})
				}
			}
			meta.Blocks = append(meta.Blocks, block)
		}
	}
	return meta
}

type sseStreamer struct {
	writer  http.ResponseWriter
	flusher http.Flusher
}

func newSSEStreamer(writer http.ResponseWriter) (*sseStreamer, error) {
	flusher, ok := writer.(http.Flusher)
	if !ok {
		return nil, errors.New("response writer does not support streaming")
	}
	return &sseStreamer{writer: writer, flusher: flusher}, nil
}

func (s *sseStreamer) SendToken(token string) error {
	payload := sseToken{Type: "token", Content: token}
	return s.send(payload)
}

func (s *sseStreamer) SendMeta(meta sseMeta) error {
	return s.send(meta)
}

func (s *sseStreamer) SendError(msg string) error {
	return s.send(map[string]string{"type": "error", "message": msg})
}

func (s *sseStreamer) SendDone() error {
	if err := s.send(sseDone{Type: "done"}); err != nil {
		return err
	}
	_, err := fmt.Fprintf(s.writer, "data: [DONE]\n\n")
	if err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

func (s *sseStreamer) SendToolStart(toolName string) error {
	return s.send(map[string]string{"type": "tool_start", "tool": toolName})
}

func (s *sseStreamer) SendToolEnd(toolName string, errMsg string) error {
	evt := map[string]any{"type": "tool_end", "tool": toolName}
	if errMsg != "" {
		evt["error"] = errMsg
	}
	return s.send(evt)
}

func (s *sseStreamer) send(payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.writer, "data: %s\n\n", data); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

func truncateTitle(message string, maxLen int) string {
	message = strings.TrimSpace(message)
	runes := []rune(message)
	if len(runes) <= maxLen {
		return message
	}
	truncated := string(runes[:maxLen])
	if lastSpace := strings.LastIndex(truncated, " "); lastSpace > maxLen/2 {
		truncated = truncated[:lastSpace]
	}
	return truncated + "..."
}

func (h *ChatHandler) logUsage(ctx context.Context, tenantID, userID, conversationID string, startedAt time.Time, tokens TokenCounts, hadError bool) {
	if h.UsageLogger == nil {
		return
	}
	h.UsageLogger.LogChatUsage(ctx, skipper.ChatUsageEvent{
		TenantID:       tenantID,
		UserID:         userID,
		ConversationID: conversationID,
		StartedAt:      startedAt,
		TokensIn:       tokens.Input,
		TokensOut:      tokens.Output,
		HadError:       hadError,
	})
}
