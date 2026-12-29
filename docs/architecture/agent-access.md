# Agent Access Architecture

Programmatic access for AI agents and autonomous clients: wallet auth, prepaid billing, x402 payments, MCP integration.

## Overview

1. **Wallet-based authentication** - Cryptographic identity via EVM wallet signatures
2. **Prepaid balance system** - Pay-as-you-go credits for wallet/agent accounts (postpaid exists for verified email)
3. **x402-compatible payments** - Gasless USDC prepaid top-ups
4. **MCP adapter** - Model Context Protocol for AI-native tool discovery

## Agent Quick Start

1. **Create or load an EVM wallet.**
2. **Call the MCP tool or GraphQL operation.**
3. **If payment is required**, the Gateway returns HTTP 402 / `INSUFFICIENT_BALANCE` with x402 requirements.
4. **Submit the signed payment** through the payment-recovery operation and
   retry the identical payment only while settlement is pending.
5. **Retry the rated operation without the payment header** after credit confirms.

```
┌─────────────────────────────────────────────────────────────────┐
│                   AI Agent / Client / Claude Code                │
└─────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────┐
│                   Gateway MCP (Hub)  bridge:18000/mcp           │
│                                                                 │
│  Runtime-discovered Gateway tools + proxied ask_consultant       │
└─────────────────────────────────────────────────────────────────┘
         │                    │                    │
         │        consumes ◄──┼──► provides        │
         │                    │                    │
         │   ┌────────────────┴──────────────┐     │
         │   ▼                               ▼     │
         │  ┌───────────────────────────────────┐  │
         │  │       Skipper (Spoke)              │  │
         │  │       skipper:18018                │  │
         │  │                                   │  │
         │  │  MCP Client ──► Gateway tools     │  │
         │  │  MCP Spoke  ──► ask_consultant     │  │
         │  │               (+ internal tools)   │  │
         │  │  Knowledge store (local pgvector)  │  │
         │  │  Heartbeat agent (direct gRPC)     │  │
         │  └───────────────────────────────────┘  │
         │                                         │
         ▼                    ▼                    ▼
┌─────────────────┐  ┌─────────────────┐  ┌─────────────────┐
│   Commodore     │  │     Purser      │  │   Periscope     │
│   (Auth/CRUD)   │  │   (Billing)     │  │   (Analytics)   │
│                 │  │                 │  │                 │
│ - Wallet→Tenant │  │ - Prepaid       │  │ - Usage by      │
│   mapping       │  │   balances      │  │   tenant/user   │
│ - Signature     │  │ - x402 settle   │  │ - API request   │
│   verification  │  │ - HD wallet     │  │   tracking      │
└─────────────────┘  └─────────────────┘  └─────────────────┘
```

---

## Discovery Endpoints

Public metadata served by the API gateway for agent and skill discovery. Source files in `docs/skills/`, routed by `api_gateway/cmd/bridge`.

| Path                                    | Standard     | Purpose                                               |
| --------------------------------------- | ------------ | ----------------------------------------------------- |
| `/.well-known/mcp.json`                 | MCP          | Server discovery (endpoint, transports, auth schemes) |
| `/.well-known/did.json`                 | W3C DID      | Decentralized identity; x402 verification + services  |
| `/.well-known/oauth-protected-resource` | RFC 8707     | OAuth resource metadata with wallet/x402 extensions   |
| `/.well-known/security.txt`             | RFC 9116     | Security contact, advisories, abuse contact (comment) |
| `/skill.json`                           | Agent Skills | Machine-readable skill metadata                       |
| `/SKILL.md`                             | Agent Skills | Human/LLM-readable quick-start guide                  |
| `/llms.txt`                             | Emerging     | LLM-friendly documentation index                      |
| `/robots.txt`                           | Standard     | Crawler directives (allows AI bots)                   |

These follow the [Agent Skills](https://agentskills.io) open standard adopted by Claude Code, OpenClaw, Cursor, Gemini CLI, and 25+ other agent products.

The source files name the hosted platform. At startup Bridge replaces those addresses with the deployment's own `GATEWAY_PUBLIC_URL`, `MARKETING_PUBLIC_URL`, `DOCS_PUBLIC_URL` and `ABUSE_EMAIL` (`api_gateway/cmd/bridge/discovery_addresses.go`), as the web app containers do for their copies. A file that needs an address that is not configured answers 404 instead of sending an agent to another deployment. The MCP `resource_metadata` pointer uses `GATEWAY_PUBLIC_URL` and is left out without it. `security@frameworks.network` is the project's mailbox on every deployment.

The DID document (`did.json`) substitutes `{{X402_GAS_WALLET_ADDRESS}}` at runtime from the environment.

---

## Wallet Authentication

EVM wallet identity system. Signature auth is currently Ethereum (EIP-191); Base/Arbitrum are used for x402 settlement.

### Headers

| Header               | Description                                 |
| -------------------- | ------------------------------------------- |
| `X-Wallet-Address`   | 0x-prefixed Ethereum address                |
| `X-Wallet-Signature` | EIP-191 `personal_sign` signature           |
| `X-Wallet-Message`   | Base64 of the UTF-8 server-issued challenge |

### Challenge issuance and exchange

Clients first call `POST /auth/wallet-challenge` or the public MCP
`request_wallet_challenge` tool with the wallet address and chain ID. Commodore
normalizes the address, creates an EIP-4361-style message, stores only its
SHA-256 hash, and expires it after five minutes. A response is similar to:

```
app.frameworks.network wants you to sign in with your Ethereum account:
0x...

Sign in to FrameWorks.

URI: https://app.frameworks.network
Version: 1
Chain ID: 1
Nonce: <server nonce>
Issued At: 2026-08-20T00:00:00Z
Expiration Time: 2026-08-20T00:05:00Z
```

- The client must sign the returned bytes verbatim; it must not construct its
  own timestamp or nonce.
- `WalletLogin` verifies the EIP-191 signature and atomically consumes the
  matching unexpired challenge. Concurrent exchange or replay has one winner.
- REST login returns a refreshable HttpOnly-cookie session. MCP header exchange
  verifies the proof without creating a session or refresh row and returns
  `X-Access-Token`, a 15-minute, non-refreshable wallet bearer. The client then
  switches to bearer/API-token auth. Each bearer request checks that its owner
  is active, the wallet remains linked, and no user-wide revocation covers it.
- Sign the original challenge bytes, then base64-encode those bytes for the
  header: SIWE messages contain newlines, which HTTP headers cannot carry.
  `request_wallet_challenge` returns `header_message` ready for that header.
- Wallet bearers carry `auth_type=wallet` and audience `bridge`, without a
  session ID or platform-operator grant. Bridge mints a fresh, one-use,
  audience-bound assertion for each downstream RPC, capped by the original
  bearer's expiry and the one-minute internal assertion lifetime.
- x402 is not accepted as authentication and cannot issue a session.
- REST and MCP wallet bootstrap calls share the public per-IP abuse bucket.
  Authentication throttling returns 429 and never produces an x402 challenge.

### Signing Examples

TypeScript (viem):

```ts
import { createWalletClient, http } from "viem";
import { privateKeyToAccount } from "viem/accounts";

const account = privateKeyToAccount("0x...");
const client = createWalletClient({ account, transport: http() });

const challenge = await fetch("https://bridge.frameworks.network/auth/wallet-challenge", {
  method: "POST",
  headers: { "content-type": "application/json" },
  body: JSON.stringify({ address: account.address, chain_id: 1 }),
}).then((response) => response.json());

const signature = await client.signMessage({ message: challenge.message });
```

Python (eth-account):

```python
from eth_account import Account
from eth_account.messages import encode_defunct
import os
import requests

challenge = requests.post(
    "https://bridge.frameworks.network/auth/wallet-challenge",
    json={"address": Account.from_key(os.environ["FRAMEWORKS_WALLET_PRIVKEY"]).address, "chain_id": 1},
).json()

signed = Account.sign_message(
    encode_defunct(text=challenge["message"]),
    private_key=os.environ["FRAMEWORKS_WALLET_PRIVKEY"]
)
signature = signed.signature.hex()
```

**Notes**

- Wallet headers are a one-time MCP/HTTP exchange, not reusable credentials.
- REST `POST /auth/wallet-login` sets HttpOnly auth cookies and returns user metadata.
- GraphQL `walletLogin` can exchange the same server-issued challenge, but
  clients should use bearer/API tokens for subsequent requests.
- MCP `list_linked_wallets`, `link_wallet`, and `unlink_wallet` mirror the
  authenticated GraphQL account controls and remain available at zero prepaid
  balance. Unlink locks the user row and refuses to remove a wallet-only
  account's final sign-in method unless a verified password sign-in is active,
  including under concurrent requests. A completed unlink ends every other
  session of the user (all of them when the caller has no interactive session),
  because a session does not record which wallet opened it.
- Each MCP HTTP request runs as the credential it carries. The
  `Mcp-Session-Id` only continues protocol state; it never lends the identity
  of the request that opened the session to a later request.
- MCP `link_email` starts the same verification flow as GraphQL `linkEmail`. The
  address and password belong to the account once the mailed link is opened.
  Once verified, `activate_free_tier` selects the canonical Free tier without
  a billing profile or collection provider and retains any prepaid credit.

### Auto-Provisioning

When a new wallet authenticates:

1. New tenant created with `billing_model = 'prepaid'` (mandatory)
2. New user created with `email = NULL`
3. Prepaid balance initialized at $0
4. Wallet identity record links wallet → user → tenant

Commodore decides this, so the REST login, the GraphQL mutation and wallet
headers on GraphQL or MCP all meet the same checks. Creating an account spends
one unit of a budget kept per client network (`commodore.wallet_signup_budgets`,
one IPv4 address or one IPv6 /64), which refills over time and allows a burst for
offices and hosts that share an address. The budget is a database row, so it
holds across replicas. An existing wallet is found before the budget is read, so
signing in is never limited by it. Creations whose client address is unknown
share one budget, and an unreadable budget refuses the creation as
`Unavailable`. A creation that fails afterwards is given back. The refusal is
`ResourceExhausted` with the reason `SIGNUP_RATE_LIMITED` and a retry delay, which
Gateway answers as 429 with `Retry-After`.

### Trust Model

| Account Type            | Billing Model         | Trust Level                     |
| ----------------------- | --------------------- | ------------------------------- |
| Wallet-only             | `prepaid` (mandatory) | Low - must load balance first   |
| Email (verified)        | Free postpaid         | Metered, zero-priced Free       |
| Wallet + verified email | User choice           | Prepaid, Free, or paid postpaid |

Separately from the billing model, a tenant is unverified until it saves a card (no charge), pays, or
an operator verifies it; an unverified tenant's streams play only as its owner's preview. A wallet
account's first top-up verifies it. See [account-verification.md](account-verification.md).

### Key Files

- `pkg/database/sql/schema` - `wallet_identities` table
- `api_control/internal/grpc` - `GetOrCreateWalletUser`, `WalletLogin`
- `pkg/auth` - EIP-191 signature verification + message validation

---

## Prepaid Balance System

Resource-based billing with prepaid credits. API and AI usage is metered and
itemized even when the current catalog prices it at zero. Delivery, bandwidth,
storage, transcoding, transcription, inference, and future model-backed work
remain separate canonical meters so pricing can change without changing the
usage contract.

Schema: `pkg/database/sql/schema` (`prepaid_balances`, `balance_transactions`)

### Enforcement

- Periscope usage summarizer runs every 5 minutes (cursor-based) and publishes usage summaries to Kafka
- Purser consumes usage summaries and deducts from `prepaid_balances`
- When balance < -$10: tenant subscription is suspended and active streams are terminated; new operations are blocked

### Top-Up Methods

1. **Card payments** - Stripe/Mollie checkout → credits balance
2. **Crypto deposits** - HD wallet address → finalized canonical receipt → credits balance
3. **x402 payments** - Gasless USDC via EIP-3009 → finalized canonical prepaid credit

New direct-deposit and x402 creation can be stopped independently with
`CRYPTO_DEPOSITS_ENABLED=false` and `X402_PAYMENTS_ENABLED=false`. Both default
to enabled. These breakers do not stop reconciliation of already-observed or
already-submitted payments.

### Key Files

- `pkg/database/sql/schema` - Balance tables
- `api_billing/internal/handlers` - Billing enforcement
- `api_billing/internal/handlers` - HD wallet derivation
- `api_billing/internal/handlers` - Deposit monitoring

### Manual custody sweep

Direct-deposit and x402 receiving addresses share
`purser.crypto_custody_addresses`. Confirmed unswept source rows move through a
four-stage platform-operator ceremony:

1. `frameworks crypto sweep plan --network <network> --out <manifest> --persist`
2. `frameworks crypto sweep sign` on an offline machine, with the matching xprv
   supplied only through descriptor 3 or higher and a versioned treasury
   allowlist, plus independent `--max-fee-gwei` and
   `--max-priority-fee-gwei` ceilings
3. `frameworks crypto sweep broadcast --bundle <bundle>` for validation, then
   `--execute --ack <bundle-checksum>`
4. `frameworks crypto sweep reconcile --batch-id <uuid> --apply`
5. For expired/failed ownership, dry-run `frameworks crypto sweep release
--batch-id <uuid> --reason <reason>`, then apply only the server-proven result
   with `--execute --ack <manifest-checksum>`.

ETH uses an offline-signed EIP-1559 raw transaction. USDC uses an
offline-signed EIP-3009 authorization and a separate online gas-relayer key;
Purser never receives the HD deposit xprv or child keys. Planning reads the
token's live EIP-712 name/version at the canonical snapshot, and broadcasting
rechecks chain, asset, source signer, amount, fees, and configured treasury.
Planning and reconciliation use the network's consensus-labelled `finalized`
head. If an RPC cannot provide it, custody operations fail closed. Allocated
deposit events remain under continuous canonicality checks; a mismatch reverses
the prepaid ledger or reopens the invoice atomically and moves the wallet to
operator review. The full two-person and interrupted-batch procedure is in
`docs/operations/sweep-ceremony.md`.

Rotate the public derivation key with
`frameworks crypto wallet rotate --xpub-file <new-xpub> --network mainnet`.
The counter never moves backwards, and every issued address retains the xpub
that created it. Sweep planning emits one signing-key group per manifest; repeat
planning until all retired-key groups are empty, and retain each retired offline
xprv until then. Rotation does not move funds automatically.

---

## x402 Protocol

FrameWorks uses the official x402 Go v2 wire types with an embedded EIP-3009
facilitator for gasless USDC `transferWithAuthorization` payments. HTTP integrations use
`PAYMENT-REQUIRED`, `PAYMENT-SIGNATURE`, and `PAYMENT-RESPONSE`; legacy v1
`X-PAYMENT` input is a compatibility fallback and is disabled by default in
production.

### How It Works

1. Authenticated client makes a rated request with insufficient balance
2. Server returns HTTP 402 with `PaymentRequirements` (payTo, asset, amount, network options)
3. Client signs EIP-3009 authorization off-chain
4. Client submits `PAYMENT-SIGNATURE` through `submitX402Payment` or MCP
   `submit_payment`
5. Purser validates the immutable tenant quote, atomically claims it, simulates
   the exact transfer, and submits it using the dedicated gas wallet
6. Purser waits for a finalized canonical receipt containing the exact USDC
   `Transfer(from, payTo, amount)` event
7. Settlement confirmation and prepaid credit commit atomically
8. The client retries the rated operation without the payment header;
   Gateway/Foghorn reload canonical billing status and run the normal
   suspension/balance policy before releasing work.

Settlement authorization is resolved after the resource owner is known. Any
authenticated tenant member may pay a `viewer://` playback requirement, and the
credit goes to the resolved stream/artifact tenant rather than the caller's
tenant. Direct top-ups and every non-viewer resource require `billing:write`
plus tenant owner/admin authority for the resolved target tenant. Demo mode does
not bypass either rule.

Direct x402 execution of a GraphQL mutation or subscription, or of an MCP tool
that changes something or does rated work, is rejected before settlement until
its owning service has registered durable idempotency. Use `submit_payment` (or the payment-recovery API) to top up, then
retry the mutation without `PAYMENT-SIGNATURE`. The access-policy catalog has an
exhaustive CI-checked strategy entry for every rated mutation.

If transaction submission has an unknown outcome, HTTP returns 503 with
`SETTLEMENT_PENDING`, the precomputed transaction hash/network, and
`retry_same_payment: true`; MCP returns the equivalent structured error. Retry
the identical payment payload. This is a FrameWorks nonterminal error, not an
official x402 `PAYMENT-RESPONSE`; that standard header is emitted only after
canonical confirmation and credit.

The identical payment always gets the result of its first settlement: pending,
confirmed or failed, also after the quote expired or the authorization was used
on chain. It is never credited or submitted twice. The same authorization with
another signature, quote or accepted terms, or from another tenant, is refused.
A read that is sent again runs again, from the credited balance.

Terminal facilitator failures preserve their machine code across HTTP and MCP
(for example, `AUTHORIZATION_USED`) instead of collapsing into a generic
payment error. A terminal code is not permission to create a replacement
authorization blindly; inspect the code and the quoted transaction state.

### Supported Networks

The embedded facilitator advertises enabled registry chains that pass live RPC,
USDC, relayer, custody, and finality readiness. A configured optional hosted
facilitator is instead intersected with its live `/supported` response. Network
identifiers are CAIP-2 (for example, `eip155:8453` for Base).

Each tenant has a stable HD-derived `payTo` address. This binds the signed
EIP-3009 recipient to the tenant receiving credit and prevents a captured
authorization from being claimed for another tenant. HD index 0 remains only
for recovery of legacy platform-address payments and is not advertised.

### 402 Response Format

```json
{
  "error": "insufficient_balance",
  "message": "Insufficient balance - please top up to continue",
  "code": "INSUFFICIENT_BALANCE",
  "operation": "resolveViewerEndpoint",
  "topup_url": "/account/billing",
  "x402Version": 2,
  "resource": {
    "url": "https://api.example.com/graphql",
    "description": "FrameWorks prepaid usage credit",
    "mimeType": "application/json"
  },
  "accepts": [
    {
      "scheme": "exact",
      "network": "eip155:8453",
      "amount": "5000000",
      "payTo": "0x...",
      "asset": "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913",
      "maxTimeoutSeconds": 60,
      "extra": {
        "name": "USD Coin",
        "version": "2",
        "assetTransferMethod": "eip3009",
        "frameworks": {
          "quoteId": "<server-quote-id>",
          "resourceClass": "graphql",
          "expiresAt": "2026-08-20T12:05:00Z"
        }
      }
    }
  ]
}
```

When Purser withholds the requirements, the 402 has no `accepts`. A refusal
with a public reason code, such as `BILLING_PROFILE_REQUIRED` with
`required_fields`, is passed through as `code` and `message`. Any other refusal
(payments disabled, settlement not ready, facilitator unavailable) is presented
as `"x402 payments are temporarily unavailable"`; Purser's detail is logged by
Bridge and counted in `bridge_x402_requirements_withheld_total{surface}`.

The quote covers the tenant's current negative balance plus
`X402_PREPAID_BUFFER_EUR_CENTS`, with `X402_TOPUP_USD_CENTS` as the minimum.
The USD/EUR rate is locked into the short-lived quote. Amount, asset, CAIP-2
network, recipient, quote ID, expiry, version, and scheme must match exactly; a
positive-payment result is never an access bypass.

### Token Limitation

x402 currently settles USDC only — EIP-3009 `transferWithAuthorization` is a USDC/EURC primitive. The schema leaves room for other EIP-3009 tokens, but the current runtime network registry exposes USDC contracts only.

The non-x402 deposit flow (`CreateCryptoTopup` → HD-derived address → on-chain monitor) supports **ETH and USDC** with a price-locked quote: `expected_amount_base_units` and `quoted_price_usd` are persisted at quote time (Chainlink ETH/USD; USDC is 1:1), and the credit at confirmation is `received_amount × locked_price`. A durable per-network JSON-RPC cursor scans USDC `Transfer` logs and native transactions into `crypto_deposit_events`; event allocation, invoice/balance changes, the wallet receipt, and ledger entry commit atomically. The scanner is idle until the HD wallet xpub is initialized; a network's first cursor starts at the finalized head while no deposit address exists on it, and production requires an explicit `CRYPTO_SCAN_START_BLOCK_<NETWORK>` anchor only to recreate a missing cursor once addresses exist. Native ETH sent by an internal contract transfer is not detected or accepted. **LPT** is reserved in the schema but rejected at the gate until a non-Chainlink price source is decided (no official LPT/USD aggregator).

### Testnet Support (Local Development Only)

`X402_INCLUDE_TESTNETS=true` adds Base Sepolia and Arbitrum Sepolia in local
development. Purser hard-rejects and never advertises testnets when
`BUILD_ENV=production`, even if the testnet flag is accidentally set.

### Embedded facilitator and optional hosted settlement

Production defaults to `X402_FACILITATOR_PROVIDER=self`. It requires a dedicated,
gas-only `X402_GAS_WALLET_PRIVKEY` and its matching
`X402_GAS_WALLET_ADDRESS`. Purser enforces the v2 exact EIP-3009 requirements,
including the token signing domain, canonical signature, 32-byte nonce,
settlement validity margin, simulation, durable nonce/quote claims, finalized
canonical receipt, and exact transfer event. RPC timeouts remain unknown
outcomes for reconciliation; they are never proof of failure or permission to
credit.

`hosted` and `cdp` remain optional providers selected explicitly with
`X402_FACILITATOR_PROVIDER`; CDP credentials are required only when `cdp` is
chosen. FrameWorks does not require or pay a hosted facilitator in the default
deployment.

### Authentication Boundary

x402 is payment, not login. Zero-value authorizations are rejected and payment
headers are not authentication credentials. Agents authenticate with the
wallet challenge flow or another normal credential, then use x402 to top up the
resolved tenant. Anonymous viewer payments are limited to the playback payment
middleware and may only target the stream owner's resolved tenant-specific
address. Authenticated GraphQL, MCP, and payment-header settlement allows any
tenant member with billing scope to fund a `viewer://` playback requirement.
Every non-viewer resource and direct tenant top-up requires `ManageBilling` for
the resolved tenant. A private resource owned by another tenant is reported as
not found so its identifier is never disclosed through authorization errors.

### Key Files

- `api_billing/internal/handlers` - Verification + settlement
- `api_billing/internal/handlers` - Network registry
- `api_billing/internal/handlers` - Balance monitoring
- `api_gateway/internal/middleware` - standard x402 v2 HTTP headers and policy re-entry

---

## MCP Adapter

Model Context Protocol integration for AI agent tool discovery, integrated into Gateway.

The Gateway acts as an MCP **hub**: it owns the platform tools and resources
directly and proxies `ask_consultant` from the Skipper spoke. Clients should use
MCP discovery methods for the live inventory instead of relying on a hard-coded
count.

| Category                 | Tools                                                                                                                                                                                                                                                 | Resources                                                                                                                                                                            | Source        |
| ------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------- |
| Account & Settings       | `get_tenant_settings`, `update_tenant_settings`, `update_billing_details`                                                                                                                                                                             | `account://status`                                                                                                                                                                   | Gateway       |
| Payment                  | `get_payment_options`, `submit_payment`                                                                                                                                                                                                               | —                                                                                                                                                                                    | Gateway       |
| Billing                  | `topup_balance`, `check_topup`, `pay_invoice`, `start_postpaid_setup`, `complete_mollie_postpaid_setup`                                                                                                                                               | `billing://balance`, `billing://pricing`, `billing://transactions`, `billing://invoices`, `billing://invoices/{invoice_id}`, `billing://payments`, `billing://payments/{payment_id}` | Gateway       |
| Streams & Keys           | `create_stream`, `update_stream`, `delete_stream`, `refresh_stream_key`, `validate_stream_key`                                                                                                                                                        | `streams://list`, `streams://{id}`, `streams://{id}/health`                                                                                                                          | Gateway       |
| Multistream              | `list_push_targets`, `create_push_target`, `update_push_target`, `delete_push_target`                                                                                                                                                                 | —                                                                                                                                                                                    | Gateway       |
| Clips                    | `create_clip`, `delete_clip`                                                                                                                                                                                                                          | —                                                                                                                                                                                    | Gateway       |
| DVR                      | `start_dvr`, `stop_dvr`, `delete_dvr`                                                                                                                                                                                                                 | —                                                                                                                                                                                    | Gateway       |
| VOD                      | `create_vod_upload`, `complete_vod_upload`, `abort_vod_upload`, `get_vod_upload_status`, `get_vod_asset`, `list_vod_assets`, `delete_vod_asset`                                                                                                       | `vod://list`, `vod://{artifact_hash}`                                                                                                                                                | Gateway       |
| Retention                | `get_retention_policy`, `set_retention_policy`, `set_stream_retention_overrides`, `update_asset_retention`, `reset_asset_retention`                                                                                                                   | —                                                                                                                                                                                    | Gateway       |
| Playback                 | `resolve_playback_endpoint`                                                                                                                                                                                                                           | —                                                                                                                                                                                    | Gateway       |
| Playback Access Control  | `list_signing_keys`, `create_signing_key`, `revoke_signing_key`, `set_playback_policy`, `clear_playback_policy`, `test_playback_access`                                                                                                               | —                                                                                                                                                                                    | Gateway       |
| Analytics                | —                                                                                                                                                                                                                                                     | `analytics://usage`, `analytics://viewers`, `analytics://geographic`, `analytics://routing`, `analytics://federation`, `analytics://network-topology`                                | Gateway       |
| QoE Diagnostics          | 6 tools (`diagnose_*`, `get_stream_health_summary`, `get_anomaly_report`)                                                                                                                                                                             | —                                                                                                                                                                                    | Gateway       |
| Support                  | `list_support_conversations`, `search_support_history`                                                                                                                                                                                                | `support://conversations`, `support://conversations/{conversation_id}`                                                                                                               | Gateway       |
| Knowledge                | `ask_consultant`                                                                                                                                                                                                                                      | `knowledge://sources`                                                                                                                                                                | Skipper spoke |
| Schema                   | `introspect_schema`, `generate_query`, `execute_query`                                                                                                                                                                                                | `schema://catalog`                                                                                                                                                                   | Gateway       |
| Infrastructure           | `browse_marketplace`, `subscribe_to_cluster`, `unsubscribe_from_cluster`, `set_preferred_cluster`, `update_cluster_marketplace`, `create_edge_cluster`, `create_enrollment_token`, `get_node_info`, `manage_node`, `set_node_mode`, `get_node_health` | `nodes://list`, `nodes://{id}`, `clusters://list`, `clusters://{id}`, `clusters://marketplace`                                                                                       | Gateway       |
| Cluster Invites & Access | `create_cluster_invite`, `revoke_cluster_invite`, `accept_cluster_invite`, `request_cluster_subscription`, `approve_subscription_request`, `reject_subscription_request`                                                                              | —                                                                                                                                                                                    | Gateway       |

Code: `api_gateway/internal/mcp/` (tools, resources, prompts, preflight), `api_consultant/internal/` (mcpclient, mcpspoke, chat orchestrator). For full tool parameters, see the [public docs](https://logbook.frameworks.network/agents/mcp/).

### MCP security contract

Every Gateway tool has an authoritative server-side policy containing its
permission scope and `read`, `write`, or `high` risk class. Registration fails
when that policy is missing. The MCP title and read-only, destructive,
idempotent, and open-world annotations are derived from the same policy, but
remain advisory hints; authorization never trusts client interpretation of
annotations.

Interactive sessions and wallet bearers use their owner's tenant role.
Platform-operator grants require an interactive session.
API tokens are fail-closed and require the tool's exact domain scope:
`account:read`, `settings:write`, `billing:*`, `streams:*`, `analytics:read`,
`support:read`, `infrastructure:*`, `developer:*`, `consultant:use`, or
`security:*`. A
high-risk tool called with an API token additionally requires
`mcp:high-risk`. Granting that scope is the owner's explicit pre-authorization
for unattended destructive, credential-changing, financially costly, or
arbitrary-query operations; per-tool confirmation fields and downstream
authorization checks still apply.

`billing:write`, `settings:write`, and non-public `infrastructure:read` /
`infrastructure:write` tools additionally require a tenant owner or admin
identity. Tokens and wallets linked to member users do not receive those tools
in `tools/list`; granting the scope alone never elevates the user's tenant role.
Public marketplace discovery remains available without that privileged role.

API-token permissions are exact matches. Coarse `read` and `write` values were
historically mintable but never matched the namespaced authorization gates, so
new tokens reject them rather than silently widening their authority. Rotate an
existing coarse token with the narrow domain scopes its automation actually
uses; omitted permissions default to `streams:read`. Retention mutations use
`billing:write`; `set_preferred_cluster` and `update_tenant_settings` use
`settings:write`.

For Quartermaster, Commodore, and Purser calls, Gateway turns a successfully
validated API token into a fresh one-minute, audience-bound JWT for each RPC
attempt. It carries the token ID, tenant role, and exact permissions. The
destination validates the audience, consumes the unique JTI in its own
database, and repeats its scope and tenant/resource decision; a captured
assertion therefore cannot be replayed. Assertions remain separate from the
interactive session JWT, never cross audiences, and are rejected by
service-only methods. Purser additionally defaults unknown API-token RPCs to
deny and binds any request `tenant_id` to the delegated tenant.

Public operations remain available without credentials. When an API token is
present, its scopes still apply to public operations so an authenticated,
tenant-enriched response cannot bypass least privilege; clients that need only
the anonymous representation can omit the token.

`tools/list`, `resources/list`, and `resources/templates/list` are filtered to
the operations and data callable by the current credential. Resource reads
enforce the corresponding read scope and unknown resources fail closed.
Unauthenticated discovery exposes only public tools and resources. Input objects
reject unknown properties, constrained values are published as JSON Schema
enums, and all successful tool results use the SDK's validated structured JSON
plus its JSON text fallback.

The HTTP transport accepts at most 256 KiB per request, expires stateful
sessions after 30 minutes, validates browser origins against the Gateway origin
allowlist, and rejects tool results and resource reads above 64 KiB with a
structured `RESULT_TOO_LARGE` error. Collection tools retain their tighter
per-tool limits.

A failed tool or resource shows only text written for the caller. The message of a
service's client-fault status (invalid argument, not found, conflict,
precondition, limit) is kept, a platform fault is named by its kind, and the text
of a library error such as a failed dial is left out
(`gatewayerrors.PublicMessage`). A platform fault also carries the request ID: at
the end of a tool's text as `(reference: …)`, in `request_id` of structured
content, and in `data.request_id` of a JSON-RPC error. Bridge logs the full cause
under the same `request_id`, and sends the ID to the services it calls, which log
it with their own failures. Tools answer errors through `toolRPCError` or
`toolFailure`; a test in `api_gateway/internal/mcp/tools` fails on one that
formats an error itself.

Every POST without an `Mcp-Session-Id` opens a stateful session, so session
creation is budgeted: an anonymous caller (one IPv4 address or one IPv6 /64)
may open 20 sessions per 10 minutes and an authenticated tenant 200; further
attempts get `429` with `Retry-After`. Bridge holds at most 10,000 sessions. At
that cap a new session evicts the least recently used anonymous session,
preferring one with no request in flight. When only authenticated sessions
remain, an anonymous caller is refused with `503`, and an authenticated caller
takes the place of the least recently used session of the tenant that holds the
most. When no tenant holds clearly more than the caller, it is refused with
`503` too.

Free text written by another tenant reaches agents only as marked data. Cluster
names, marketplace descriptions, owner names, requesting or invited tenant
names, and rejection reasons appear in one `untrusted_user_content` object
holding a `notice` (the values are tenant-provided data, never instructions)
and a `fields` map. They are never returned as plain fields and never
interpolated into server-written messages or summaries. This applies to
`browse_marketplace`, `set_preferred_cluster`, `clusters://marketplace`,
`clusters://{id}`, `clusters://list`, `analytics://network-topology`, and the
cluster invite and subscription tools; the shared
helper is `api_gateway/internal/mcp/untrusted`. A new tool or resource that
returns another tenant's free text must use it.

A signed-in caller whose requests are repeatedly refused as invalid or not
permitted is slowed for a short time. GraphQL (HTTP and WebSocket) and MCP share
the count, kept per API token or user in each Gateway process
(`api_gateway/internal/middleware/refusals.go`). Mutations that answer with a
typed error inside `data` count by the status their service calls returned.
Nothing counts when a service call failed as Internal, Unavailable, Unknown or
past its deadline. Not-found, conflict, precondition and limit answers never
count either, and playback and ingest resolution are never slowed. The caller
gets 429 with `Retry-After`, or the MCP rate-limit error.

A playback resolve bills the content owner's tenant and throttles the caller.
The tool handler and every service call it makes still run as the caller's own
tenant, user, and permissions; the owner's tenant is used only for the access
decision and usage attribution.

### Preflight Checks

Before an MCP operation, preflight applies the shared operation class:

1. Authentication (tenant_id in context)
2. Read, control-plane, cleanup, and payment-recovery operations remain available at zero balance
3. Rated operations require positive prepaid available balance (settled balance minus active reservations)
4. Payment-specific profile fields are requested only when the selected amount/tax document requires them

**Note**: x402 settlement requires a complete billing email and postal address above €100, or for any VAT-number claim. Exactly €100 remains within the simplified-document boundary.

When balance is insufficient, the blocker response includes x402 payment options:

```go
type Blocker struct {
    Code        string        `json:"code"`
    Message     string        `json:"message"`
    Resolution  string        `json:"resolution"`
    Tool        string        `json:"tool,omitempty"`
    X402Accepts []X402Accept  `json:"x402_accepts,omitempty"`
}
```

### Hub-and-Spoke Architecture

The Gateway MCP acts as the **hub** — the single unified tool surface for external agents. Skipper (the AI Video Consultant) is a **spoke** that both consumes and provides tools through MCP.

**Gateway → Skipper (spoke)**: The Gateway proxies `ask_consultant` from Skipper's spoke endpoint (`/mcp/spoke`). The spoke authenticates via service token. The Gateway injects `tenant_id` from the caller's JWT context into forwarded arguments. The spoke also registers internal tools (`search_knowledge`, `search_web`) used by the orchestrator's pipeline but not exposed to external agents.

**Skipper → Gateway (client)**: Skipper's chat orchestrator consumes Gateway tools (QoE diagnostics, stream management, etc.) via an MCP client connection. Per-call JWT injection ensures each tool invocation carries the end user's auth context.

**Heartbeat agent**: Skipper's background heartbeat agent still uses direct gRPC clients (Periscope, Commodore, Purser, Quartermaster) for proactive health monitoring. These run as system-level operations without user JWT context.

Both directions degrade gracefully — if the other service is unavailable at startup, the dependent features log a warning and remain disabled.

---

## Node Provisioning

Agents can provision and manage their own edge nodes. The full flow:

1. **Create an edge cluster** via MCP `create_edge_cluster` — returns a bootstrap enrollment token and Foghorn address
2. **Generate additional tokens** via `create_enrollment_token` for the same cluster
3. **Provision edge nodes** with the CLI:
   ```
   frameworks edge provision --enrollment-token <token> --ssh user@host
   ```
4. **Monitor node health** via `get_node_info` (static registration data) or `get_node_health` (live metrics from Foghorn)
5. **Manage node lifecycle** — two paths:
   - **CLI path** (local or SSH): `frameworks edge mode draining`, `frameworks edge mode maintenance`, `frameworks edge mode normal`
   - **API path** (no SSH needed): `set_node_mode` MCP tool → Gateway → Commodore → Foghorn
6. **Guided CLI** via `manage_node` — returns CLI commands for status, diagnose, logs

### Two Management Paths

| Path | Flow                                                 | Use case                              |
| ---- | ---------------------------------------------------- | ------------------------------------- |
| CLI  | Agent → Helmsman HTTP → Foghorn control stream       | Agent has shell access (local or SSH) |
| API  | Agent → Gateway MCP → Commodore proxy → Foghorn gRPC | Agent has no shell access to the edge |

Both paths update state in Foghorn's Redis-backed state store. The routing effect (stop assigning new viewers) is immediate across all Foghorn instances via Redis pub/sub. The CLI path additionally pushes a `ConfigSeed` to Helmsman over the bidirectional control stream.

### Key Files

- `cli/cmd` — CLI commands (`provision`, `mode`, `status`, `doctor`, `logs`)
- `api_sidecar/internal/handlers` — Helmsman HTTP endpoints (`/node/mode`)
- `api_sidecar/internal/control` — Upstream mode change via control stream
- `api_balancing/internal/control` — Foghorn handler for `ModeChangeRequest`
- `api_balancing/internal/grpc` — Foghorn `NodeControlService` (SetNodeOperationalMode, GetNodeHealth)
- `api_control/internal/grpc` — Commodore `NodeManagementService` proxy
- `api_gateway/internal/mcp/tools` — MCP tools

---

## Crypto tax documents and VAT

### Document dispatch

- Confirmed direct-crypto and x402 top-ups are the VAT tax point. Later usage consumes already-invoiced credit and is not a second VAT event.
- Payments of at most €100 use `purser.simplified_invoices` when the applicable evidence policy permits the customer-anonymous path.
- Payments over €100, and payments carrying a VAT-number claim, require a legal
  billing name, email, and postal address and use `purser.crypto_invoices`.
- The document kind and customer tax profile are frozen on the x402 quote or direct-deposit address before payment instructions are exposed. Profile changes after that point do not rewrite the document evidence.
- The invoice stores the confirmed top-up date, service `FrameWorks prepaid
usage credit`, quantity one, supplier registration/VAT identity, and the
  payment quote's original FX rate/source/timestamp. Rendering never fetches a
  later rate.
- A VAT-number format check never enables reverse charge. Purser calls the
  official VIES `checkVat` service, caches the result for 24 hours, and persists
  a hashed/masked validation record. Reverse charge requires both a current
  valid VIES result and a customer country different from `SUPPLIER_COUNTRY`;
  a domestic VAT identifier receives domestic VAT.
- x402 readiness requires supplier name, address, company-registration number,
  VAT number, and ISO country;
  production also requires scanner anchors. The embedded facilitator is the production default; a hosted provider is optional.

The record stores billing country and GeoIP country separately and never treats
the settlement network as customer location. A complete billing address is the
customer country for full invoices. Anonymous simplified top-ups use the
supplier-country standard VAT rate; GeoIP is retained only as audit metadata and
does not hide the document. A conflict remains visible on the record but is not
an account-wide payment blocker. Only successful VIES evidence enables reverse
charge.

Schema: `pkg/database/sql/schema` (`simplified_invoices`, `crypto_invoices`, `x402_payment_quotes`, `crypto_wallets`)

Configuration: See the dev compose configuration and environment files under `config/env`.

After a deployment, operators run `frameworks crypto smoke --base-url <bridge>`
to prove that public wallet metadata and challenge issuance are reachable
without authentication or payment. The command uses a fixed non-customer
address and never signs or consumes the challenge. The separate authenticated
`frameworks crypto readiness --output json` command checks live settlement,
scanner, tax, relayer, and custody dependencies.
