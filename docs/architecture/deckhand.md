# Deckhand - Support Messaging System

Deckhand provides native in-app messaging for FrameWorks using Chatwoot as the backend storage and agent dashboard. Users interact with a custom chat UI while support agents use Chatwoot.

### Chatwoot Manual Setup

Chatwoot admin configuration must be done manually after deployment:

1. Create API channel inbox (not website widget)
2. Add custom attributes: `tenant_id`, `page_url`, `subject`
3. Configure webhook URL: `http://deckhand:18015/webhooks/chatwoot`
4. Enable events: `conversation_created`, `conversation_updated`, `message_created`, `message_updated`

Chatwoot requires Redis for background jobs. Deckhand also uses Redis when `REDIS_ADDR` is configured to deduplicate Chatwoot webhooks for 5 minutes. Chatwoot does not support webhook HMAC ([#9354](https://github.com/chatwoot/chatwoot/issues/9354)) — security relies on Docker network isolation.

## Architecture

```
┌─────────────┐     ┌──────────────┐     ┌───────────┐     ┌───────────┐
│   Webapp    │────▶│   Bridge     │────▶│  Deckhand │────▶│  Chatwoot │
│  /messages  │◀────│  (GraphQL)   │◀────│  (gRPC)   │◀────│  (API)    │
└─────────────┘     └──────────────┘     └─────┬─────┘     └───────────┘
                                               │
                         Real-time replies     ▼
                    ┌───────────┐     ┌───────────────┐
                    │ Signalman │◀────│    Decklog    │
                    │ (WebSocket)│    │ (Kafka ingest)│
                    └───────────┘     └───────────────┘
```

## Why Sidecar Pattern?

Deckhand acts as an adapter between FrameWorks and Chatwoot:

| Concern              | Without Deckhand                     | With Deckhand                  |
| -------------------- | ------------------------------------ | ------------------------------ |
| Chatwoot webhooks    | Bridge receives (violates stateless) | Deckhand receives              |
| Enrichment logic     | Bridge mixes concerns                | Deckhand owns                  |
| Real-time broadcast  | Bridge → Signalman (awkward)         | Deckhand → Decklog → Signalman |
| Chatwoot HTTP client | Lives in Bridge                      | Lives in Deckhand              |

Bridge stays a pure GraphQL gateway. Deckhand owns all Chatwoot integration.

## Components

### Deckhand Service (`api_ticketing/`)

**gRPC Server** - Called by Bridge:

- `ListConversations` - Pages of all conversations of the tenant, most recently active first
- `SearchConversations` - Search the message text of the tenant's own conversations
- `GetConversation` - Single conversation by ID
- `CreateConversation` - Start new support thread
- `CreateConversation` enriches Chatwoot contact with tenant name (Quartermaster) and billing email (Purser)
- `ListMessages` - The newest messages of a conversation, or the newest before a message
- `SendMessage` - User sends message

### Tenant isolation

A user, API-token or wallet credential acts only for the tenant in its claims; a
request that names another tenant is refused with `PermissionDenied`. A service
credential acts for the tenant the request names, or else the one in its metadata.

A conversation belongs to the tenant in its `tenant_id` attribute, or else to the
identifier of its Chatwoot contact. `GetConversation`, `ListMessages` and
`SendMessage` answer `NotFound` both for an unknown conversation number and for one
of another tenant, because the numbers are sequential. A Chatwoot failure stays an
error.

Search never queries the whole Chatwoot account. It searches the conversations of
the tenant's contact through `source_id`, then lists the tenant's conversations
under any other contact through the `tenant_id` attribute and matches their messages
itself. Without the `tenant_id` attribute definition from the setup steps, that
second part is left out and logged as an error.

The conversation list reads the same two sources without a text query. Chatwoot's own
list of a contact's conversations ends after 20 and has no pages, so it is not used.

### What customers see of a conversation

Customers see what they and the agents wrote to each other, automatic messages
from Chatwoot, and the conversation's status. `chatwoot.Message.ForCustomer`
decides which messages those are, and the message type decides the sender:
incoming is `USER`, outgoing is `AGENT`, an automatic message is `SYSTEM`.

- Private notes are for agents. Deckhand adds one with customer context.
- Activity messages (assignment, priority, label, status, anything newer) stay
  with the agents. Chatwoot sends them as text in the account's language that
  names the agent, without a field for the kind of change. The customer sees a
  status change through the status itself; a snoozed conversation is `PENDING`.

`chatwootMsgToProto` is the only place that builds a message for a response and
converts no other message. A conversation's last message, update time and place
in the list follow the newest message the customer can read, `ListMessages`
returns and counts only such messages, and a search hit needs a match in one of
them. The webhook handler publishes a live event for the same messages only, and
`conversation_updated` only when Chatwoot lists `status` in `changed_attributes`.

### Contacts

Chatwoot allows an email on one contact only. A tenant whose billing email is
already on another contact gets a contact without an email.

**HTTP Webhook Handler** - Called by Chatwoot:

- `POST /webhooks/chatwoot` - Receives `conversation_created`, `conversation_updated`, `message_created`, `message_updated` events

**Chatwoot Client** - Proxies to Chatwoot API:

- Contact management (find/create by tenant_id)
- Conversation CRUD
- Message sending
- Private notes for agent context

### Enrichment

When a conversation is created, Deckhand fetches context and posts a private note:

```
Quartermaster ──▶ tenant name, created date
Purser ──▶ billing email, tier, status
Webhook payload ──▶ page URL
```

Agents see:

```markdown
## Customer Context

**Tenant:** Acme Corp
**Email:** billing@acme.com
**Plan:** Pro (active)
**Member since:** Mar 2024
**Page:** /streams/abc123
```

### Real-Time Flow

When an agent replies in Chatwoot (not with a private note):

1. Chatwoot sends `message_created` webhook to Deckhand
2. Deckhand creates a `ServiceEvent` (`message_received`)
3. Sends to Decklog via `SendServiceEvent()`
4. Decklog publishes to Kafka `service_events`
5. Signalman routes to `CHANNEL_MESSAGING` subscribers
6. WebSocket pushes to user's browser

## Data Model

Proto: `pkg/proto`. GraphQL types: `pkg/graphql` (Conversation, Message, ConversationStatus).

Configuration: See the dev compose configuration and environment files under `config/env`.

## Signalman Integration

Messaging uses dedicated channel and event type:

```go
// Channel routing (api_realtime/cmd/signalman/main.go)
case "message_lifecycle", "message_received", "message_updated", "conversation_created", "conversation_updated":
    return signalmanpb.Channel_CHANNEL_MESSAGING

// Event type mapping
case "message_lifecycle", "message_received", "message_updated", "conversation_created", "conversation_updated":
    return signalmanpb.EventType_EVENT_TYPE_MESSAGE_LIFECYCLE
```

Clients subscribe to `CHANNEL_MESSAGING` to receive real-time message updates.
