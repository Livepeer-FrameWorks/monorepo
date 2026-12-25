package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"frameworks/api_ticketing/internal/chatwoot"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ChatwootWebhookPayload represents the webhook payload from Chatwoot
// NOTE: Chatwoot webhook structure varies by event type:
// - conversation_created: conversation ID is in the "id" field at root level
// - message_created: conversation ID is nested at "conversation.id"
type ChatwootWebhookPayload struct {
	Event            string                 `json:"event"`
	ID               int64                  `json:"id"`
	InboxID          int64                  `json:"inbox_id,omitempty"`
	AccountID        int64                  `json:"account_id,omitempty"`
	Status           string                 `json:"status,omitempty"`
	Subject          string                 `json:"subject,omitempty"`
	CustomAttributes map[string]interface{} `json:"custom_attributes,omitempty"`
	Sender           *ChatwootSender        `json:"sender,omitempty"`
	Content          string                 `json:"content,omitempty"`
	ContentType      string                 `json:"content_type,omitempty"`
	MessageType      string                 `json:"message_type,omitempty"` // "incoming", "outgoing", "activity", "template"
	Private          bool                   `json:"private,omitempty"`      // agent note the customer must not learn of
	// Conversation events: [{"status": {"previous_value": ..., "current_value": ...}}, ...]
	ChangedAttributes json.RawMessage `json:"changed_attributes,omitempty"`
	UpdatedAt         json.RawMessage `json:"updated_at,omitempty"`
	// Nested conversation object for message events
	Conversation *ChatwootConversation `json:"conversation,omitempty"`
}

// ChatwootConversation represents the nested conversation in message events
type ChatwootConversation struct {
	ID               int64                  `json:"id"`
	InboxID          int64                  `json:"inbox_id,omitempty"`
	AccountID        int64                  `json:"account_id,omitempty"`
	Status           string                 `json:"status,omitempty"`
	CustomAttributes map[string]interface{} `json:"custom_attributes,omitempty"`
}

// ChatwootSender represents the sender in a Chatwoot webhook
type ChatwootSender struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	Type  string `json:"type"` // "user" or "contact"
}

// forCustomer reports whether the customer may learn of the event. The live
// events tell the customer's open pages that something happened and when, so
// this follows chatwoot.Message.ForCustomer for messages, and of a changed
// conversation only its status counts.
func (p *ChatwootWebhookPayload) forCustomer() bool {
	switch p.Event {
	case "message_created", "message_updated":
		switch p.MessageType {
		case "incoming", "outgoing", "template":
			return !p.Private
		}
		return false
	case "conversation_updated":
		var changes []map[string]json.RawMessage
		if json.Unmarshal(p.ChangedAttributes, &changes) != nil {
			return false
		}
		return slices.ContainsFunc(changes, func(change map[string]json.RawMessage) bool {
			_, status := change["status"]
			return status
		})
	}
	return !p.Private
}

// fromCustomer reports whether the customer wrote the message. Their own page
// already shows it, so it is not sent back as a live event.
func (p *ChatwootWebhookPayload) fromCustomer() bool {
	return p.MessageType == "incoming"
}

// messageSender names who wrote a message that did not come from the customer.
func (p *ChatwootWebhookPayload) messageSender() string {
	if p.MessageType == "outgoing" {
		return "AGENT"
	}
	return "SYSTEM"
}

// GetConversationID returns the conversation ID, handling different payload structures.
// For conversation events, the ID is at the root level.
// For message events, it's nested in the conversation object.
func (p *ChatwootWebhookPayload) GetConversationID() int64 {
	if p.Conversation != nil && p.Conversation.ID != 0 {
		return p.Conversation.ID
	}
	// For conversation_* events, the root ID is the conversation ID
	return p.ID
}

// GetCustomAttributes returns custom attributes, checking both root and nested conversation.
func (p *ChatwootWebhookPayload) GetCustomAttributes() map[string]interface{} {
	// For message events, custom_attributes may be on the nested conversation
	if p.Conversation != nil && p.Conversation.CustomAttributes != nil {
		return p.Conversation.CustomAttributes
	}
	return p.CustomAttributes
}

// GetAccountID returns the account ID from either root or nested conversation.
func (p *ChatwootWebhookPayload) GetAccountID() int64 {
	if p.AccountID != 0 {
		return p.AccountID
	}
	if p.Conversation != nil {
		return p.Conversation.AccountID
	}
	return 0
}

// GetInboxID returns the inbox ID from either root or nested conversation.
func (p *ChatwootWebhookPayload) GetInboxID() int64 {
	if p.InboxID != 0 {
		return p.InboxID
	}
	if p.Conversation != nil {
		return p.Conversation.InboxID
	}
	return 0
}

// HandleChatwootWebhook handles incoming webhooks from Chatwoot
func HandleChatwootWebhook(c *gin.Context) {
	body, err := c.GetRawData()
	if err != nil {
		deps.Logger.WithError(err).Warn("Failed to read Chatwoot webhook body")
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}

	// NOTE: Chatwoot does not support webhook signature verification (HMAC).
	// See: https://github.com/chatwoot/chatwoot/issues/9354
	// Security relies on internal Docker network isolation.

	// Restore body for JSON binding
	c.Request.Body = io.NopCloser(bytes.NewBuffer(body))

	var payload ChatwootWebhookPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		deps.Logger.WithError(err).Warn("Failed to parse Chatwoot webhook payload")
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}

	if isDuplicate, err := isChatwootWebhookDuplicate(c.Request.Context(), payload); err != nil {
		deps.Logger.WithError(err).Warn("Chatwoot webhook dedup check failed")
	} else if isDuplicate {
		deps.Logger.WithFields(map[string]interface{}{
			"event":           payload.Event,
			"conversation_id": payload.GetConversationID(),
		}).Debug("Duplicate Chatwoot webhook ignored")
		c.JSON(http.StatusOK, gin.H{"status": "duplicate"})
		return
	}

	deps.Metrics.WebhooksReceived.WithLabelValues(payload.Event).Inc()

	deps.Logger.WithFields(map[string]interface{}{
		"event":           payload.Event,
		"conversation_id": payload.GetConversationID(),
	}).Info("Received Chatwoot webhook")

	if !payload.forCustomer() {
		c.JSON(http.StatusOK, gin.H{"status": "internal"})
		return
	}

	switch payload.Event {
	case "conversation_created":
		handleConversationCreated(c, payload)
	case "conversation_updated":
		handleConversationUpdated(c, payload)
	case "message_created":
		handleMessageCreated(c, payload)
	case "message_updated":
		handleMessageUpdated(c, payload)
	default:
		// Acknowledge but ignore other events
		c.JSON(http.StatusOK, gin.H{"status": "ignored"})
	}
}

func isChatwootWebhookDuplicate(ctx context.Context, payload ChatwootWebhookPayload) (bool, error) {
	if deps.Redis == nil {
		return false, nil
	}

	err := deps.Redis.SetArgs(ctx, webhookKey(payload), "1", redis.SetArgs{Mode: "NX", TTL: 5 * time.Minute}).Err()
	if errors.Is(err, redis.Nil) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// webhookKey names one delivery. Every update of a conversation has the same
// ID, so its update time tells two of them apart.
func webhookKey(payload ChatwootWebhookPayload) string {
	key := fmt.Sprintf("deckhand:webhooks:chatwoot:%s:%d:%d", payload.Event, payload.ID, payload.GetConversationID())
	if payload.Event == "conversation_updated" {
		key += ":" + string(payload.UpdatedAt)
	}
	return key
}

// handleConversationCreated enriches a new conversation with tenant context
func handleConversationCreated(c *gin.Context, payload ChatwootWebhookPayload) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	// Extract tenant_id from custom attributes
	tenantID, ok := payload.CustomAttributes["tenant_id"].(string)
	if !ok || tenantID == "" {
		deps.Logger.Warn("Conversation created without tenant_id")
		c.JSON(http.StatusOK, gin.H{"status": "no_tenant"})
		return
	}

	conversationID := payload.GetConversationID()

	deps.Logger.WithFields(map[string]interface{}{
		"conversation_id": conversationID,
		"tenant_id":       tenantID,
	}).Info("Enriching conversation with tenant context")

	// Fetch tenant info from Quartermaster
	var tenantName string
	var tenantCreatedAt time.Time
	if deps.Quartermaster != nil {
		tenant, err := deps.Quartermaster.GetTenant(ctx, tenantID)
		if err != nil {
			deps.Logger.WithError(err).Warn("Failed to fetch tenant info")
			deps.Metrics.EnrichmentCalls.WithLabelValues("quartermaster", "error").Inc()
		} else if tenant != nil && tenant.Tenant != nil {
			deps.Metrics.EnrichmentCalls.WithLabelValues("quartermaster", "ok").Inc()
			tenantName = tenant.Tenant.Name
			if tenant.Tenant.CreatedAt != nil {
				tenantCreatedAt = tenant.Tenant.CreatedAt.AsTime()
			}
		}
	}

	// Fetch billing info from Purser
	var billingEmail, tierName, billingStatus string
	if deps.Purser != nil {
		billing, err := deps.Purser.GetBillingStatus(ctx, tenantID)
		if err != nil {
			deps.Logger.WithError(err).Warn("Failed to fetch billing info")
			deps.Metrics.EnrichmentCalls.WithLabelValues("purser", "error").Inc()
		} else if billing != nil {
			deps.Metrics.EnrichmentCalls.WithLabelValues("purser", "ok").Inc()
			billingStatus = billing.BillingStatus
			if billing.Subscription != nil {
				billingEmail = billing.Subscription.BillingEmail
			}
			if billing.Tier != nil {
				tierName = billing.Tier.DisplayName
			}
		}
	}

	// Extract page URL from custom attributes
	pageURL, _ := payload.CustomAttributes["page_url"].(string)

	// Format enrichment note
	note := formatEnrichmentNote(tenantID, tenantName, tenantCreatedAt, billingEmail, tierName, billingStatus, pageURL)

	// Post as private note to Chatwoot
	if deps.ChatwootBaseURL != "" && deps.ChatwootToken != "" {
		client := chatwoot.NewClient(chatwoot.Config{
			BaseURL:   deps.ChatwootBaseURL,
			APIToken:  deps.ChatwootToken,
			AccountID: int(payload.AccountID),
			InboxID:   int(payload.InboxID),
		})

		_, err := client.CreateNote(ctx, conversationID, note)
		if err != nil {
			deps.Logger.WithError(err).Warn("Failed to post enrichment note")
			deps.Metrics.ChatwootAPICalls.WithLabelValues("create_note", "error").Inc()
		} else {
			deps.Metrics.ChatwootAPICalls.WithLabelValues("create_note", "ok").Inc()
		}
	}

	// Broadcast conversation creation via service_events
	if deps.QuartermasterEvents != nil {
		ml := &ipcpb.MessageLifecycleData{
			EventType:      ipcpb.MessageLifecycleData_EVENT_TYPE_CONVERSATION_CREATED,
			ConversationId: strconv.FormatInt(conversationID, 10),
			Timestamp:      time.Now().Unix(),
		}
		if tenantID != "" {
			ml.TenantId = &tenantID
		}

		event := &ipcpb.ServiceEvent{
			EventType: "conversation_created",
			Timestamp: timestamppb.Now(),
			Source:    "deckhand",
			TenantId:  tenantID,
			Payload:   &ipcpb.ServiceEvent_SupportEvent{SupportEvent: ml},
		}
		if _, err := deps.QuartermasterEvents.EnqueueServiceEvent(c.Request.Context(), event); err != nil {
			deps.Logger.WithError(err).Warn("Failed to broadcast conversation_created via Decklog")
		}
	}

	c.JSON(http.StatusOK, gin.H{"status": "enriched"})
}

// formatEnrichmentNote creates a formatted note with customer context
func formatEnrichmentNote(tenantID, tenantName string, createdAt time.Time, billingEmail, tierName, billingStatus, pageURL string) string {
	note := "## Customer Context\n\n"

	if tenantName != "" {
		note += fmt.Sprintf("**Tenant:** %s\n", tenantName)
	} else {
		note += fmt.Sprintf("**Tenant ID:** %s\n", tenantID)
	}

	if billingEmail != "" {
		note += fmt.Sprintf("**Email:** %s\n", billingEmail)
	}

	if tierName != "" {
		if billingStatus != "" {
			note += fmt.Sprintf("**Plan:** %s (%s)\n", tierName, billingStatus)
		} else {
			note += fmt.Sprintf("**Plan:** %s\n", tierName)
		}
	}

	if !createdAt.IsZero() {
		note += fmt.Sprintf("**Member since:** %s\n", createdAt.Format("Jan 2006"))
	}

	if pageURL != "" {
		note += fmt.Sprintf("**Page:** %s\n", pageURL)
	}

	return note
}

// handleMessageCreated broadcasts new messages for real-time updates
func handleMessageCreated(c *gin.Context, payload ChatwootWebhookPayload) {
	if payload.fromCustomer() {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	sender := payload.messageSender()

	// Broadcast agent messages to webapp via Decklog → Signalman
	tenantID, _ := payload.GetCustomAttributes()["tenant_id"].(string)
	if tenantID != "" && deps.QuartermasterEvents != nil {
		conversationID := payload.GetConversationID()
		msgID := strconv.FormatInt(payload.ID, 10)

		ml := &ipcpb.MessageLifecycleData{
			EventType:      ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_CREATED,
			ConversationId: strconv.FormatInt(conversationID, 10),
			MessageId:      &msgID,
			Sender:         &sender,
			Timestamp:      time.Now().Unix(),
		}
		ml.TenantId = &tenantID

		event := &ipcpb.ServiceEvent{
			EventType: "message_received",
			Timestamp: timestamppb.Now(),
			Source:    "deckhand",
			TenantId:  tenantID,
			Payload:   &ipcpb.ServiceEvent_SupportEvent{SupportEvent: ml},
		}

		if _, err := deps.QuartermasterEvents.EnqueueServiceEvent(c.Request.Context(), event); err != nil {
			deps.Logger.WithError(err).Warn("Failed to broadcast message via Decklog")
			deps.Metrics.MessagesSent.WithLabelValues("error").Inc()
		} else {
			deps.Logger.WithFields(map[string]interface{}{
				"conversation_id": conversationID,
				"tenant_id":       tenantID,
				"message_id":      payload.ID,
				"sender":          sender,
			}).Debug("Broadcasted message via Decklog")
			deps.Metrics.MessagesSent.WithLabelValues("broadcast").Inc()
		}
	}

	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func handleConversationUpdated(c *gin.Context, payload ChatwootWebhookPayload) {
	tenantID, _ := payload.GetCustomAttributes()["tenant_id"].(string)
	if tenantID == "" || deps.QuartermasterEvents == nil {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}

	conversationID := payload.GetConversationID()
	status := payload.Status
	if status == "snoozed" {
		status = "pending" // the customer-facing statuses have no snoozed
	}
	ml := &ipcpb.MessageLifecycleData{
		EventType:      ipcpb.MessageLifecycleData_EVENT_TYPE_CONVERSATION_UPDATED,
		ConversationId: strconv.FormatInt(conversationID, 10),
		Status:         &status,
		Timestamp:      time.Now().Unix(),
	}
	ml.TenantId = &tenantID

	event := &ipcpb.ServiceEvent{
		EventType: "conversation_updated",
		Timestamp: timestamppb.Now(),
		Source:    "deckhand",
		TenantId:  tenantID,
		Payload:   &ipcpb.ServiceEvent_SupportEvent{SupportEvent: ml},
	}

	if _, err := deps.QuartermasterEvents.EnqueueServiceEvent(c.Request.Context(), event); err != nil {
		deps.Logger.WithError(err).Warn("Failed to broadcast conversation_updated via Decklog")
	}

	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func handleMessageUpdated(c *gin.Context, payload ChatwootWebhookPayload) {
	if payload.fromCustomer() {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	sender := payload.messageSender()

	tenantID, _ := payload.GetCustomAttributes()["tenant_id"].(string)
	if tenantID != "" && deps.QuartermasterEvents != nil {
		conversationID := payload.GetConversationID()
		msgID := strconv.FormatInt(payload.ID, 10)

		ml := &ipcpb.MessageLifecycleData{
			EventType:      ipcpb.MessageLifecycleData_EVENT_TYPE_MESSAGE_UPDATED,
			ConversationId: strconv.FormatInt(conversationID, 10),
			MessageId:      &msgID,
			Sender:         &sender,
			Timestamp:      time.Now().Unix(),
		}
		ml.TenantId = &tenantID

		event := &ipcpb.ServiceEvent{
			EventType: "message_updated",
			Timestamp: timestamppb.Now(),
			Source:    "deckhand",
			TenantId:  tenantID,
			Payload:   &ipcpb.ServiceEvent_SupportEvent{SupportEvent: ml},
		}

		if _, err := deps.QuartermasterEvents.EnqueueServiceEvent(c.Request.Context(), event); err != nil {
			deps.Logger.WithError(err).Warn("Failed to broadcast message_updated via Decklog")
		}
	}

	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
