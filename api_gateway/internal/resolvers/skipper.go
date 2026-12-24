package resolvers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/middleware"
	skipperpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"
)

// DoSkipperChat opens a streaming gRPC Chat call to Skipper and relays
// events to a channel suitable for a GraphQL subscription.
func (r *Resolver) DoSkipperChat(ctx context.Context, input model.SkipperChatInput) (<-chan model.SkipperChatEvent, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return nil, err
	}
	if r.Clients.Skipper == nil {
		return nil, fmt.Errorf("skipper service unavailable")
	}
	user, err := middleware.RequireAuth(ctx)
	if err != nil {
		return nil, fmt.Errorf("authentication required: %w", err)
	}

	// Build the gRPC request with user context already on ctx (from middleware).
	req := &skipperpb.SkipperChatRequest{
		Message: input.Message,
	}
	if input.ConversationID != nil {
		req.ConversationId = *input.ConversationID
	}
	if input.PageURL != nil {
		req.PageUrl = *input.PageURL
	}
	if input.Mode != nil {
		switch *input.Mode {
		case model.SkipperModeDocs:
			req.Mode = "docs"
		}
	}

	_ = user // auth context is already propagated via gRPC interceptor

	stream, err := r.Clients.Skipper.Chat(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to start skipper chat: %w", err)
	}

	// Skipper refuses a chat before its first event. Reading that event here
	// returns the refusal as the operation's error on every transport.
	first, err := stream.Recv()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("failed to start skipper chat: %w", err)
	}

	ch := make(chan model.SkipperChatEvent, 32)
	go func() {
		defer close(ch)
		for evt, recvErr := first, err; ; evt, recvErr = stream.Recv() {
			if recvErr != nil {
				if !errors.Is(recvErr, io.EOF) {
					r.Logger.WithError(recvErr).Warn("Skipper gRPC stream error")
				}
				return
			}
			gqlEvt := convertSkipperEvent(evt)
			if gqlEvt == nil {
				continue
			}
			select {
			case ch <- gqlEvt:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func convertSkipperEvent(evt *skipperpb.SkipperChatEvent) model.SkipperChatEvent {
	switch e := evt.GetEvent().(type) {
	case *skipperpb.SkipperChatEvent_Token:
		return model.SkipperToken{Content: e.Token.GetContent()}
	case *skipperpb.SkipperChatEvent_ToolStart:
		return model.SkipperToolStartEvent{Tool: e.ToolStart.GetToolName()}
	case *skipperpb.SkipperChatEvent_ToolEnd:
		m := model.SkipperToolEndEvent{Tool: e.ToolEnd.GetToolName()}
		if e.ToolEnd.GetError() != "" {
			s := e.ToolEnd.GetError()
			m.Error = &s
		}
		return m
	case *skipperpb.SkipperChatEvent_Meta:
		meta := e.Meta
		citations := make([]*model.SkipperCitation, 0, len(meta.GetCitations()))
		for _, c := range meta.GetCitations() {
			citations = append(citations, &model.SkipperCitation{Label: c.GetLabel(), URL: c.GetUrl()})
		}
		external := make([]*model.SkipperCitation, 0, len(meta.GetExternalLinks()))
		for _, c := range meta.GetExternalLinks() {
			external = append(external, &model.SkipperCitation{Label: c.GetLabel(), URL: c.GetUrl()})
		}
		details := make([]*model.SkipperToolDet, 0, len(meta.GetDetails()))
		for _, d := range meta.GetDetails() {
			var payload any
			if d.GetPayload() != nil {
				payload = sanitizeSkipperJSON(d.GetPayload().AsMap())
			}
			details = append(details, &model.SkipperToolDet{Title: d.GetTitle(), Payload: payload})
		}
		var blocks []*model.SkipperConfidenceBlock
		if len(meta.GetBlocks()) > 1 {
			blocks = make([]*model.SkipperConfidenceBlock, 0, len(meta.GetBlocks()))
			for _, b := range meta.GetBlocks() {
				blockSources := make([]*model.SkipperCitation, 0, len(b.GetSources()))
				for _, s := range b.GetSources() {
					blockSources = append(blockSources, &model.SkipperCitation{
						Label: s.GetLabel(), URL: s.GetUrl(),
					})
				}
				blocks = append(blocks, &model.SkipperConfidenceBlock{
					Content:    b.GetContent(),
					Confidence: b.GetConfidence(),
					Sources:    blockSources,
				})
			}
		}
		return model.SkipperMeta{
			Confidence:    meta.GetConfidence(),
			Citations:     citations,
			ExternalLinks: external,
			Details:       details,
			Blocks:        blocks,
		}
	case *skipperpb.SkipperChatEvent_Done:
		return model.SkipperDone{
			ConversationID: e.Done.GetConversationId(),
			TokensInput:    int(e.Done.GetTokensInput()),
			TokensOutput:   int(e.Done.GetTokensOutput()),
		}
	default:
		return nil
	}
}

// DoSkipperConversations lists Skipper conversations for the current user.
func (r *Resolver) DoSkipperConversations(ctx context.Context, limit *int, offset *int) ([]*model.SkipperConversationSummary, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return nil, err
	}
	if r.Clients.Skipper == nil {
		return nil, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return nil, fmt.Errorf("authentication required: %w", err)
	}

	l := int32(50)
	if limit != nil && *limit > 0 {
		l = int32(*limit)
	}
	o := int32(0)
	if offset != nil && *offset > 0 {
		o = int32(*offset)
	}
	resp, err := r.Clients.Skipper.ListConversations(ctx, l, o)
	if err != nil {
		return nil, fmt.Errorf("failed to list conversations: %w", err)
	}

	out := make([]*model.SkipperConversationSummary, 0, len(resp.GetConversations()))
	for _, c := range resp.GetConversations() {
		out = append(out, &model.SkipperConversationSummary{
			ID:        c.GetId(),
			Title:     c.GetTitle(),
			CreatedAt: c.GetCreatedAt().AsTime(),
			UpdatedAt: c.GetUpdatedAt().AsTime(),
		})
	}
	return out, nil
}

// DoSkipperConversation gets a single Skipper conversation with messages.
func (r *Resolver) DoSkipperConversation(ctx context.Context, id string) (*model.SkipperConversation, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return nil, err
	}
	if r.Clients.Skipper == nil {
		return nil, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return nil, fmt.Errorf("authentication required: %w", err)
	}

	resp, err := r.Clients.Skipper.GetConversation(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get conversation: %w", err)
	}

	msgs := make([]*model.SkipperMessage, 0, len(resp.GetMessages()))
	for _, m := range resp.GetMessages() {
		msg := &model.SkipperMessage{
			ID:           m.GetId(),
			Role:         m.GetRole(),
			Content:      m.GetContent(),
			TokensInput:  int(m.GetTokenCountInput()),
			TokensOutput: int(m.GetTokenCountOutput()),
			CreatedAt:    m.GetCreatedAt().AsTime(),
		}
		if conf := m.GetConfidence(); conf != "" {
			msg.Confidence = &conf
		}
		if src := m.GetSourcesJson(); src != "" {
			var parsed any
			if json.Unmarshal([]byte(src), &parsed) == nil {
				if sanitized := sanitizeSkipperJSON(parsed); sanitized != nil {
					msg.Sources = sanitized
				}
			}
		}
		if tools := m.GetToolsUsedJson(); tools != "" {
			var parsed any
			if json.Unmarshal([]byte(tools), &parsed) == nil {
				if sanitized := sanitizeSkipperJSON(parsed); sanitized != nil {
					msg.ToolsUsed = sanitized
				}
			}
		}
		if blocks := m.GetConfidenceBlocksJson(); blocks != "" {
			var parsed any
			if json.Unmarshal([]byte(blocks), &parsed) == nil {
				if sanitized := sanitizeSkipperJSON(parsed); sanitized != nil {
					msg.ConfidenceBlocks = sanitized
				}
			}
		}
		msgs = append(msgs, msg)
	}

	return &model.SkipperConversation{
		ID:        resp.GetId(),
		Title:     resp.GetTitle(),
		Messages:  msgs,
		CreatedAt: resp.GetCreatedAt().AsTime(),
		UpdatedAt: resp.GetUpdatedAt().AsTime(),
	}, nil
}

const (
	skipperMaxDepth             = 6
	skipperMaxCollectionEntries = 200
	skipperMaxStringLen         = 4000
)

var skipperSensitiveKeys = map[string]struct{}{
	"authorization": {},
	"auth":          {},
	"cookie":        {},
	"internal":      {},
	"jwt":           {},
	"password":      {},
	"secret":        {},
	"session":       {},
	"token":         {},
}

func sanitizeSkipperJSON(value any) any {
	return sanitizeSkipperJSONDepth(value, 0)
}

func sanitizeSkipperJSONDepth(value any, depth int) any {
	if depth > skipperMaxDepth {
		return nil
	}

	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
		out := make(map[string]any, len(v))
		count := 0
		for key, val := range v {
			if isSkipperSensitiveKey(key) {
				continue
			}
			sanitized := sanitizeSkipperJSONDepth(val, depth+1)
			if sanitized == nil {
				continue
			}
			out[key] = sanitized
			count++
			if count >= skipperMaxCollectionEntries {
				break
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		if len(v) == 0 {
			return nil
		}
		out := make([]any, 0, len(v))
		for i, val := range v {
			if i >= skipperMaxCollectionEntries {
				break
			}
			sanitized := sanitizeSkipperJSONDepth(val, depth+1)
			if sanitized != nil {
				out = append(out, sanitized)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case string:
		if len(v) > skipperMaxStringLen {
			return v[:skipperMaxStringLen]
		}
		return v
	case bool, float64, float32, int, int32, int64, uint, uint32, uint64, nil:
		return v
	default:
		return nil
	}
}

func isSkipperSensitiveKey(key string) bool {
	if key == "" {
		return true
	}
	lower := strings.ToLower(key)
	if strings.HasPrefix(lower, "_") {
		return true
	}
	if _, ok := skipperSensitiveKeys[lower]; ok {
		return true
	}
	for _, fragment := range []string{"token", "secret", "password", "cookie", "session", "jwt", "bearer"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

// DoDeleteSkipperConversation deletes a Skipper conversation.
func (r *Resolver) DoDeleteSkipperConversation(ctx context.Context, id string) (bool, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return false, err
	}
	if middleware.IsDemoMode(ctx) {
		return false, errDemoUnavailable("Skipper conversations")
	}
	if r.Clients.Skipper == nil {
		return false, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return false, fmt.Errorf("authentication required: %w", err)
	}

	if _, err := r.Clients.Skipper.DeleteConversation(ctx, id); err != nil {
		return false, fmt.Errorf("failed to delete conversation: %w", err)
	}
	return true, nil
}

// DoUpdateSkipperConversation updates the title of a Skipper conversation.
func (r *Resolver) DoUpdateSkipperConversation(ctx context.Context, id, title string) (*model.SkipperConversationSummary, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Skipper conversations")
	}
	if r.Clients.Skipper == nil {
		return nil, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return nil, fmt.Errorf("authentication required: %w", err)
	}

	resp, err := r.Clients.Skipper.UpdateConversationTitle(ctx, id, title)
	if err != nil {
		return nil, fmt.Errorf("failed to update conversation: %w", err)
	}
	return &model.SkipperConversationSummary{
		ID:        resp.GetId(),
		Title:     resp.GetTitle(),
		CreatedAt: resp.GetCreatedAt().AsTime(),
		UpdatedAt: resp.GetUpdatedAt().AsTime(),
	}, nil
}

// DoSkipperReports lists investigation reports for the current tenant.
func (r *Resolver) DoSkipperReports(ctx context.Context, limit, offset *int) (*model.SkipperReportsConnection, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return nil, err
	}
	if r.Clients.Skipper == nil {
		return nil, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return nil, fmt.Errorf("authentication required: %w", err)
	}

	l := int32(20)
	if limit != nil && *limit > 0 {
		l = int32(*limit)
	}
	o := int32(0)
	if offset != nil && *offset > 0 {
		o = int32(*offset)
	}
	resp, err := r.Clients.Skipper.ListReports(ctx, l, o)
	if err != nil {
		return nil, fmt.Errorf("failed to list reports: %w", err)
	}

	return &model.SkipperReportsConnection{
		Nodes:       resp.GetReports(),
		TotalCount:  int(resp.GetTotalCount()),
		UnreadCount: int(resp.GetUnreadCount()),
	}, nil
}

// DoSkipperReport fetches a single investigation report by id for the current tenant.
// Lookups are tenant-scoped by the Skipper service, so any failure (including a
// missing or cross-tenant id) surfaces as an error to the caller.
func (r *Resolver) DoSkipperReport(ctx context.Context, id string) (*skipperpb.SkipperReport, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return nil, err
	}
	if r.Clients.Skipper == nil {
		return nil, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return nil, fmt.Errorf("authentication required: %w", err)
	}

	resp, err := r.Clients.Skipper.GetReport(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get report: %w", err)
	}
	return resp, nil
}

// DoSkipperUnreadReportCount returns the unread investigation report count.
func (r *Resolver) DoSkipperUnreadReportCount(ctx context.Context) (int, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return 0, err
	}
	if r.Clients.Skipper == nil {
		return 0, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return 0, fmt.Errorf("authentication required: %w", err)
	}

	resp, err := r.Clients.Skipper.GetUnreadReportCount(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get unread count: %w", err)
	}
	return int(resp.GetCount()), nil
}

// DoMarkSkipperReportsRead marks investigation reports as read.
func (r *Resolver) DoMarkSkipperReportsRead(ctx context.Context, ids []string) (int, error) {
	if err := middleware.RequirePermission(ctx, "consultant:use"); err != nil {
		return 0, err
	}
	if middleware.IsDemoMode(ctx) {
		return 0, errDemoUnavailable("Skipper reports")
	}
	if r.Clients.Skipper == nil {
		return 0, fmt.Errorf("skipper service unavailable")
	}
	if _, err := middleware.RequireAuth(ctx); err != nil {
		return 0, fmt.Errorf("authentication required: %w", err)
	}

	resp, err := r.Clients.Skipper.MarkReportsRead(ctx, ids)
	if err != nil {
		return 0, fmt.Errorf("failed to mark reports read: %w", err)
	}
	return int(resp.GetMarkedCount()), nil
}

// DoSkipperReportCreatedAt resolves the createdAt timestamp from proto.
func (r *Resolver) DoSkipperReportCreatedAt(obj *skipperpb.SkipperReport) (*time.Time, error) {
	if ts := obj.GetCreatedAt(); ts != nil && ts.IsValid() {
		t := ts.AsTime()
		return &t, nil
	}
	return nil, nil
}

// DoSkipperReportReadAt resolves the readAt timestamp from proto.
func (r *Resolver) DoSkipperReportReadAt(obj *skipperpb.SkipperReport) (*time.Time, error) {
	if ts := obj.GetReadAt(); ts != nil && ts.IsValid() {
		t := ts.AsTime()
		return &t, nil
	}
	return nil, nil
}
