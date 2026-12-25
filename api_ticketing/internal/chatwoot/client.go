package chatwoot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Client wraps the Chatwoot API
type Client struct {
	baseURL    string
	apiToken   string
	accountID  int
	inboxID    int
	httpClient *http.Client
}

// Config holds client configuration
type Config struct {
	BaseURL   string
	APIToken  string
	AccountID int
	InboxID   int
}

// NewClient creates a new Chatwoot API client
func NewClient(cfg Config) *Client {
	return &Client{
		baseURL:   cfg.BaseURL,
		apiToken:  cfg.APIToken,
		accountID: cfg.AccountID,
		inboxID:   cfg.InboxID,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// Contact represents a Chatwoot contact
type Contact struct {
	ID               int64             `json:"id"`
	Identifier       string            `json:"identifier,omitempty"` // External identifier (tenant_id)
	Name             string            `json:"name"`
	Email            string            `json:"email,omitempty"`
	CustomAttributes map[string]string `json:"custom_attributes,omitempty"`
	ContactInboxes   []ContactInbox    `json:"contact_inboxes,omitempty"`
}

// ContactInbox links a contact to an inbox. Conversations can be queried by its
// source ID.
type ContactInbox struct {
	SourceID string `json:"source_id"`
}

// Conversation represents a Chatwoot conversation
type Conversation struct {
	ID               int64             `json:"id"`
	AccountID        int64             `json:"account_id"`
	InboxID          int64             `json:"inbox_id"`
	Status           string            `json:"status"` // open, resolved, pending
	CreatedAt        int64             `json:"created_at"`
	LastActivityAt   int64             `json:"last_activity_at,omitempty"`
	UnreadCount      int               `json:"unread_count"`
	CustomAttributes map[string]string `json:"custom_attributes,omitempty"`
	Meta             *ConversationMeta `json:"meta,omitempty"`
	Messages         []Message         `json:"messages,omitempty"`
}

// ConversationMeta contains metadata about a conversation
type ConversationMeta struct {
	Sender *Contact `json:"sender,omitempty"`
}

// Message represents a Chatwoot message
type Message struct {
	ID             int64  `json:"id"`
	ConversationID int64  `json:"conversation_id"`
	Content        string `json:"content"`
	ContentType    string `json:"content_type"` // text, input_select, cards, form
	MessageType    int    `json:"message_type"` // 0=incoming, 1=outgoing, 2=activity
	Private        bool   `json:"private"`
	CreatedAt      int64  `json:"created_at"`
	Sender         *struct {
		ID   int64  `json:"id"`
		Type string `json:"type"` // user, contact
		Name string `json:"name"`
	} `json:"sender,omitempty"`
}

type contactListEnvelope struct {
	Payload []Contact `json:"payload"`
}

type createContactEnvelope struct {
	Payload struct {
		Contact Contact `json:"contact"`
	} `json:"payload"`
}

type conversationListEnvelope struct {
	Payload []Conversation `json:"payload"`
}

type conversationSearchEnvelope struct {
	Data struct {
		Payload []Conversation `json:"payload"`
	} `json:"data"`
}

type messageListEnvelope struct {
	Payload []Message `json:"payload"`
}

// MessagePageSize is how many messages Chatwoot returns per page.
const MessagePageSize = 20

// MessageType constants matching Chatwoot's enum
const (
	MessageTypeIncoming = 0 // From contact (customer)
	MessageTypeOutgoing = 1 // From agent
	MessageTypeActivity = 2 // System activity message
	MessageTypeTemplate = 3 // Automatic message to the customer
)

// ForCustomer reports whether the customer may learn of the message. A private
// note is for agents only. An activity message is text in the account's
// language that names the agent, without data that tells a status change from
// an assignment, a label or a priority, so customers get the conversation's
// status instead of any activity message.
func (m *Message) ForCustomer() bool {
	switch m.MessageType {
	case MessageTypeIncoming, MessageTypeOutgoing, MessageTypeTemplate:
		return !m.Private
	}
	return false
}

// FindOrCreateContact finds a contact by source_id or creates one. Chatwoot
// keeps emails unique per account, so a contact whose email is taken is created
// without it: adopting the other contact would also adopt its conversations.
func (c *Client) FindOrCreateContact(ctx context.Context, sourceID, name, email string) (*Contact, error) {
	contact, err := c.GetContactBySourceID(ctx, sourceID)
	if err == nil && contact != nil {
		return contact, nil
	}

	contact, err = c.CreateContact(ctx, sourceID, name, email)
	if err == nil {
		return contact, nil
	}
	if email != "" {
		if contact, err = c.CreateContact(ctx, sourceID, name, ""); err == nil {
			return contact, nil
		}
	}

	// A concurrent request may have created the contact since the first lookup.
	if existing, lookupErr := c.GetContactBySourceID(ctx, sourceID); lookupErr == nil && existing != nil {
		return existing, nil
	}
	return nil, fmt.Errorf("failed to find or create contact: %w", err)
}

// GetContactBySourceID finds a contact by their source identifier (tenant_id)
func (c *Client) GetContactBySourceID(ctx context.Context, sourceID string) (*Contact, error) {
	endpoint := fmt.Sprintf("%s/api/v1/accounts/%d/contacts/search?q=%s", c.baseURL, c.accountID, url.QueryEscape(sourceID))

	resp, err := c.doRequest(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("search contacts: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search contacts: status %d", resp.StatusCode)
	}

	var result contactListEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	// Find exact match by identifier
	for _, contact := range result.Payload {
		if contact.Identifier == sourceID {
			return &contact, nil
		}
	}

	return nil, nil // Not found
}

// CreateContact creates a new contact in Chatwoot
func (c *Client) CreateContact(ctx context.Context, sourceID, name, email string) (*Contact, error) {
	url := fmt.Sprintf("%s/api/v1/accounts/%d/contacts", c.baseURL, c.accountID)

	body := map[string]interface{}{
		"inbox_id":   c.inboxID,
		"identifier": sourceID,
		"name":       name,
		"email":      email,
	}

	resp, err := c.doRequest(ctx, "POST", url, body)
	if err != nil {
		return nil, fmt.Errorf("create contact: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("create contact: status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var result createContactEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &result.Payload.Contact, nil
}

// ListConversations returns conversations for a contact
func (c *Client) ListConversations(ctx context.Context, contactID int64, page, perPage int) ([]Conversation, int, error) {
	url := fmt.Sprintf("%s/api/v1/accounts/%d/contacts/%d/conversations", c.baseURL, c.accountID, contactID)

	resp, err := c.doRequest(ctx, "GET", url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("list conversations: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("list conversations: status %d", resp.StatusCode)
	}

	var result conversationListEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, 0, fmt.Errorf("decode response: %w", err)
	}

	return result.Payload, len(result.Payload), nil
}

// SearchConversations returns one page of a contact's conversations that have a
// message containing query. sourceID is one of the contact's ContactInboxes;
// Chatwoot searches the whole account without it, so an empty one is refused.
func (c *Client) SearchConversations(ctx context.Context, sourceID, query string, page int) ([]Conversation, error) {
	if sourceID == "" {
		return nil, errors.New("search conversations: source ID required")
	}
	params := url.Values{}
	params.Set("q", query)
	params.Set("status", "all")
	params.Set("source_id", sourceID)
	params.Set("page", strconv.Itoa(max(page, 1)))
	endpoint := fmt.Sprintf("%s/api/v1/accounts/%d/conversations?%s", c.baseURL, c.accountID, params.Encode())

	resp, err := c.doRequest(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("search conversations: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search conversations: status %d", resp.StatusCode)
	}

	var result conversationSearchEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return result.Data.Payload, nil
}

// ErrTenantAttributeUndefined reports that the Chatwoot account does not define
// tenant_id as a conversation attribute, so conversations cannot be queried by it.
var ErrTenantAttributeUndefined = errors.New("chatwoot does not define the tenant_id conversation attribute")

// ListTenantConversations returns one page of the conversations whose tenant_id
// attribute is tenantID, under whichever contact they are.
func (c *Client) ListTenantConversations(ctx context.Context, tenantID string, page int) ([]Conversation, error) {
	if tenantID == "" {
		return nil, errors.New("list tenant conversations: tenant ID required")
	}
	endpoint := fmt.Sprintf("%s/api/v1/accounts/%d/conversations/filter?page=%d", c.baseURL, c.accountID, max(page, 1))
	body := map[string]any{
		"payload": []map[string]any{{
			"attribute_key":   "tenant_id",
			"filter_operator": "equal_to",
			"values":          []string{tenantID},
		}},
	}

	resp, err := c.doRequest(ctx, "POST", endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("list tenant conversations: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnprocessableEntity {
		return nil, ErrTenantAttributeUndefined
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list tenant conversations: status %d", resp.StatusCode)
	}

	var result conversationListEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return result.Payload, nil
}

// GetConversation returns a single conversation by ID
func (c *Client) GetConversation(ctx context.Context, conversationID int64) (*Conversation, error) {
	url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations/%d", c.baseURL, c.accountID, conversationID)

	resp, err := c.doRequest(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("get conversation: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get conversation: status %d", resp.StatusCode)
	}

	var conv Conversation
	if err := json.NewDecoder(resp.Body).Decode(&conv); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &conv, nil
}

// CreateConversation creates a new conversation for a contact
func (c *Client) CreateConversation(ctx context.Context, contactID int64, subject string, customAttrs map[string]string) (*Conversation, error) {
	url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations", c.baseURL, c.accountID)

	// NOTE: Chatwoot has no native "subject" field for conversations.
	// Store subject in custom_attributes (business data), not additional_attributes (browser info).
	if subject != "" {
		if customAttrs == nil {
			customAttrs = make(map[string]string)
		}
		customAttrs["subject"] = subject
	}

	body := map[string]interface{}{
		"inbox_id":          c.inboxID,
		"contact_id":        contactID,
		"custom_attributes": customAttrs,
	}

	resp, err := c.doRequest(ctx, "POST", url, body)
	if err != nil {
		return nil, fmt.Errorf("create conversation: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("create conversation: status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var conv Conversation
	if err := json.NewDecoder(resp.Body).Decode(&conv); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &conv, nil
}

// ListMessagesBefore returns the page of messages that precedes the message
// beforeID, oldest first. Without beforeID it returns the newest page.
func (c *Client) ListMessagesBefore(ctx context.Context, conversationID, beforeID int64) ([]Message, error) {
	endpoint := fmt.Sprintf("%s/api/v1/accounts/%d/conversations/%d/messages", c.baseURL, c.accountID, conversationID)
	if beforeID > 0 {
		endpoint += fmt.Sprintf("?before=%d", beforeID)
	}

	resp, err := c.doRequest(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list messages: status %d", resp.StatusCode)
	}

	// Chatwoot returns {"payload": [...messages...], "meta": {...}}
	var result messageListEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return result.Payload, nil
}

// SendMessage sends a message in a conversation
func (c *Client) SendMessage(ctx context.Context, conversationID int64, content string, private bool) (*Message, error) {
	url := fmt.Sprintf("%s/api/v1/accounts/%d/conversations/%d/messages", c.baseURL, c.accountID, conversationID)

	messageType := "incoming" // From customer to agent
	if private {
		// Chatwoot counts every incoming message as unread, private ones too.
		messageType = "outgoing"
	}
	body := map[string]interface{}{
		"content":      content,
		"message_type": messageType,
		"private":      private,
	}

	resp, err := c.doRequest(ctx, "POST", url, body)
	if err != nil {
		return nil, fmt.Errorf("send message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("send message: status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var msg Message
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &msg, nil
}

// CreateNote adds a private note to a conversation (for enrichment)
func (c *Client) CreateNote(ctx context.Context, conversationID int64, content string) (*Message, error) {
	return c.SendMessage(ctx, conversationID, content, true)
}

// doRequest executes an HTTP request with auth headers
func (c *Client) doRequest(ctx context.Context, method, url string, body interface{}) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyBytes, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api_access_token", c.apiToken)

	return c.httpClient.Do(req)
}

// Ping checks Chatwoot API connectivity for the configured account.
func (c *Client) Ping(ctx context.Context) error {
	url := fmt.Sprintf("%s/api/v1/accounts/%d", c.baseURL, c.accountID)
	resp, err := c.doRequest(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("chatwoot ping: status %d", resp.StatusCode)
	}
	return nil
}
