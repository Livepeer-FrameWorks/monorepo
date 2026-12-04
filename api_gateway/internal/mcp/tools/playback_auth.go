package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/resolvers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RegisterPlaybackAuthTools registers playback policy and signing-key
// management tools for agent workflows.
func RegisterPlaybackAuthTools(server *mcp.Server, serviceClients *clients.ServiceClients, _ *resolvers.Resolver, logger logging.Logger) {
	addTool(server,
		&mcp.Tool{
			Name:        "list_signing_keys",
			Description: "List the tenant's playback signing keys. Filter by status='active' or status='revoked'; empty returns all.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args ListSigningKeysInput) (*mcp.CallToolResult, any, error) {
			return handleListSigningKeys(ctx, args, serviceClients, logger)
		},
	)

	addTool(server,
		&mcp.Tool{
			Name: "create_signing_key",
			Description: "Generate a new ES256 playback signing keypair. The PRIVATE PEM is returned ONCE in the response and never stored or returned again — capture it before discarding the response. " +
				"Up to 10 active keys per tenant. Requires confirm=\"CREATE SIGNING KEY\".",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args CreateSigningKeyInput) (*mcp.CallToolResult, any, error) {
			return handleCreateSigningKey(ctx, args, serviceClients, logger)
		},
	)

	addTool(server,
		&mcp.Tool{
			Name:        "revoke_signing_key",
			Description: "Mark an active signing key revoked. Tokens minted with this kid are denied after session re-evaluation. Requires confirm=\"REVOKE SIGNING KEY\".",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args RevokeSigningKeyInput) (*mcp.CallToolResult, any, error) {
			return handleRevokeSigningKey(ctx, args, serviceClients, logger)
		},
	)

	addTool(server,
		&mcp.Tool{
			Name: "set_playback_policy",
			Description: "Set or update the playback access policy on a stream, VOD asset, clip, or recording. " +
				"Exactly one of stream_id / vod_asset_id / clip_id / dvr_recording_id must be provided. " +
				playbackPolicyScopeDescription +
				"For JWT policy: provide allowed_kids and optionally required_audience / required_claims. " +
				"For webhook policy: provide url and webhook_secret (HMAC key). " +
				"Mutating a policy invalidates Foghorn caches and re-fires USER_NEW for affected sessions. Requires confirm=\"SET PLAYBACK POLICY\".",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args SetPlaybackPolicyInput) (*mcp.CallToolResult, any, error) {
			return handleSetPlaybackPolicy(ctx, args, serviceClients, logger)
		},
	)

	addTool(server,
		&mcp.Tool{
			Name: "clear_playback_policy",
			Description: "Make a stream / VOD asset / clip / recording publicly playable by clearing its access policy. " +
				playbackPolicyScopeDescription +
				"Foghorn caches drop and active sessions re-evaluate. Requires confirm=\"CLEAR PLAYBACK POLICY\".",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args ClearPlaybackPolicyInput) (*mcp.CallToolResult, any, error) {
			return handleClearPlaybackPolicy(ctx, args, serviceClients, logger)
		},
	)
}

// playbackPolicyScopeDescription tells an agent which media a change reaches.
const playbackPolicyScopeDescription = "A stream change applies to the live stream and to its recordings that are still running, with their chapters; " +
	"ended recordings, their chapters and the stream's clips keep their policy unless apply_to_existing_media is true, " +
	"which also writes the policy onto all of them and replaces any policies set on them individually (uploaded VODs never change). " +
	"A recording change applies to the recording and all its chapters; a chapter cannot be changed on its own. "

// ===== Inputs =====

type ListSigningKeysInput struct {
	Status string `json:"status,omitempty" jsonschema:"Filter: 'active' | 'revoked'. Empty returns all."`
	Limit  int32  `json:"limit,omitempty" jsonschema:"Page size. Default 50."`
}

type CreateSigningKeyInput struct {
	Name    string `json:"name" jsonschema:"Human-readable label for the key (e.g. 'primary-2026', 'staging-rotation')."`
	Confirm string `json:"confirm" jsonschema:"Must be exactly 'CREATE SIGNING KEY'."`
}

type RevokeSigningKeyInput struct {
	ID      string `json:"id" jsonschema:"Signing key ID (commodore.signing_keys.id, UUID) to revoke."`
	Confirm string `json:"confirm" jsonschema:"Must be exactly 'REVOKE SIGNING KEY'."`
}

type SetPlaybackPolicyInput struct {
	StreamID             string `json:"stream_id,omitempty" jsonschema:"Stream ID (Stream.id). Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	VodAssetID           string `json:"vod_asset_id,omitempty" jsonschema:"VOD asset ID. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	ClipID               string `json:"clip_id,omitempty" jsonschema:"Clip ID. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	DvrRecordingID       string `json:"dvr_recording_id,omitempty" jsonschema:"Recording ID or dvr_hash. Its chapters follow it. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	ApplyToExistingMedia bool   `json:"apply_to_existing_media,omitempty" jsonschema:"stream_id only: also write the policy onto the stream's existing recordings, chapters and clips, replacing their own policies. Default false."`
	Type                 string `json:"type" jsonschema:"Policy type: 'public' | 'jwt' | 'webhook'."`
	// JWT fields
	AllowedKids      []string          `json:"allowed_kids,omitempty" jsonschema:"JWT only: signing-key kids that may mint tokens for this resource. Empty = any active key; blank kids are rejected."`
	RequiredAudience []string          `json:"required_audience,omitempty" jsonschema:"JWT only: required aud claim values (token must contain at least one)."`
	RequiredClaims   map[string]string `json:"required_claims,omitempty" jsonschema:"JWT only: claim name → JSON-encoded expected value. The token's claim must match exactly."`
	// Webhook fields
	WebhookURL       string         `json:"webhook_url,omitempty" jsonschema:"Webhook only: HTTPS URL to POST a USER_NEW-style payload to. Public IPs only (SSRF-blocked at create time)."`
	WebhookSecret    string         `json:"webhook_secret,omitempty" jsonschema:"Webhook only: HMAC secret used to sign payloads. Encrypted at rest, never returned in queries."`
	WebhookTimeoutMs int32          `json:"webhook_timeout_ms,omitempty" jsonschema:"Webhook only: outbound POST timeout. Server caps at 10000; default 5000."`
	WebhookContext   map[string]any `json:"webhook_context,omitempty" jsonschema:"Webhook only: JSON object (at most 4 KiB) sent as context in every access request."`
	// Origin restriction (jwt and webhook)
	AllowedOrigins []string `json:"allowed_origins,omitempty" jsonschema:"JWT or webhook only: sites allowed to embed the content, each '*' or scheme://host[:port]. Empty = no restriction."`
	Confirm        string   `json:"confirm" jsonschema:"Must be exactly 'SET PLAYBACK POLICY'."`
}

type ClearPlaybackPolicyInput struct {
	StreamID             string `json:"stream_id,omitempty" jsonschema:"Stream ID. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	VodAssetID           string `json:"vod_asset_id,omitempty" jsonschema:"VOD asset ID. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	ClipID               string `json:"clip_id,omitempty" jsonschema:"Clip ID. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	DvrRecordingID       string `json:"dvr_recording_id,omitempty" jsonschema:"Recording ID or dvr_hash. Its chapters follow it. Provide exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id."`
	ApplyToExistingMedia bool   `json:"apply_to_existing_media,omitempty" jsonschema:"stream_id only: also make the stream's existing recordings, chapters and clips public, replacing their own policies. Default false."`
	Confirm              string `json:"confirm" jsonschema:"Must be exactly 'CLEAR PLAYBACK POLICY'."`
}

// ===== Result shapes =====

type SigningKeyResult struct {
	ID           string `json:"id"`
	Kid          string `json:"kid"`
	Name         string `json:"name"`
	Algorithm    string `json:"algorithm"`
	PublicKeyPEM string `json:"public_key_pem"`
	Status       string `json:"status"`
	CreatedAt    string `json:"created_at,omitempty"`
	LastUsedAt   string `json:"last_used_at,omitempty"`
	RevokedAt    string `json:"revoked_at,omitempty"`
}

type CreateSigningKeyResult struct {
	SigningKey    SigningKeyResult `json:"signing_key"`
	PrivateKeyPEM string           `json:"private_key_pem"` // shown ONCE
	Warning       string           `json:"warning"`
}

type ListSigningKeysResult struct {
	Keys []SigningKeyResult `json:"keys"`
}

type PlaybackPolicyResult struct {
	StreamID       string `json:"stream_id,omitempty"`
	VodAssetID     string `json:"vod_asset_id,omitempty"`
	ClipID         string `json:"clip_id,omitempty"`
	DvrRecordingID string `json:"dvr_recording_id,omitempty"`
	RequiresAuth   bool   `json:"requires_auth"`
}

// ===== Handlers =====

func handleListSigningKeys(ctx context.Context, args ListSigningKeysInput, c *clients.ServiceClients, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 50
	}
	resp, err := c.Commodore.ListSigningKeys(ctx, args.Status, limit, "")
	if err != nil {
		logger.WithError(err).Warn("list_signing_keys failed")
		return toolError(fmt.Sprintf("list signing keys: %v", err))
	}
	out := ListSigningKeysResult{Keys: make([]SigningKeyResult, 0, len(resp.GetSigningKeys()))}
	for _, k := range resp.GetSigningKeys() {
		out.Keys = append(out.Keys, signingKeyToResult(k))
	}
	return toolSuccess(out)
}

func handleCreateSigningKey(ctx context.Context, args CreateSigningKeyInput, c *clients.ServiceClients, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	if result, meta, err := requireConfirmation(args.Confirm, "CREATE SIGNING KEY"); result != nil || meta != nil || err != nil {
		return result, meta, err
	}
	if strings.TrimSpace(args.Name) == "" {
		return toolError("name is required")
	}
	resp, err := c.Commodore.CreateSigningKey(ctx, args.Name)
	if err != nil {
		logger.WithError(err).Warn("create_signing_key failed")
		return toolError(fmt.Sprintf("create signing key: %v", err))
	}
	return toolSuccess(CreateSigningKeyResult{
		SigningKey:    signingKeyToResult(resp.GetSigningKey()),
		PrivateKeyPEM: resp.GetPrivateKeyPem(),
		Warning:       "PRIVATE KEY IS RETURNED ONCE. Capture it now; FrameWorks does not store it and cannot return it again. Lost keys must be revoked and replaced.",
	})
}

func handleRevokeSigningKey(ctx context.Context, args RevokeSigningKeyInput, c *clients.ServiceClients, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	if result, meta, err := requireConfirmation(args.Confirm, "REVOKE SIGNING KEY"); result != nil || meta != nil || err != nil {
		return result, meta, err
	}
	if args.ID == "" {
		return toolError("id is required")
	}
	resp, err := c.Commodore.RevokeSigningKey(ctx, args.ID)
	if err != nil {
		logger.WithError(err).Warn("revoke_signing_key failed")
		return toolError(fmt.Sprintf("revoke signing key: %v", err))
	}
	return toolSuccess(signingKeyToResult(resp))
}

func handleSetPlaybackPolicy(ctx context.Context, args SetPlaybackPolicyInput, c *clients.ServiceClients, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	if result, meta, err := requireConfirmation(args.Confirm, "SET PLAYBACK POLICY"); result != nil || meta != nil || err != nil {
		return result, meta, err
	}
	if vErr := validatePlaybackTarget(args.StreamID, args.VodAssetID, args.ClipID, args.DvrRecordingID, args.ApplyToExistingMedia); vErr != nil {
		return toolError(vErr.Error())
	}
	policyType := strings.ToLower(strings.TrimSpace(args.Type))
	switch policyType {
	case "public", "jwt", "webhook":
	default:
		return toolError(`type must be "public", "jwt", or "webhook"`)
	}

	req := &commodorepb.SetPlaybackPolicyRequest{
		StreamId:             args.StreamID,
		VodAssetId:           args.VodAssetID,
		ClipId:               args.ClipID,
		DvrRecordingId:       args.DvrRecordingID,
		ApplyToExistingMedia: args.ApplyToExistingMedia,
		Type:                 policyType,
	}
	if policyType == "jwt" {
		req.Jwt = &commodorepb.PlaybackJwtPolicy{
			AllowedKids:        args.AllowedKids,
			RequiredAudience:   args.RequiredAudience,
			RequiredClaimsJson: args.RequiredClaims,
		}
	}
	if policyType == "webhook" {
		if args.WebhookURL == "" {
			return toolError("webhook_url is required for type=webhook")
		}
		contextJSON := ""
		if len(args.WebhookContext) > 0 {
			encoded, encErr := json.Marshal(args.WebhookContext)
			if encErr != nil {
				return toolError("webhook_context must be a JSON object")
			}
			contextJSON = string(encoded)
		}
		req.Webhook = &commodorepb.PlaybackWebhookPolicy{
			Url:         args.WebhookURL,
			SecretPt:    args.WebhookSecret,
			TimeoutMs:   args.WebhookTimeoutMs,
			ContextJson: contextJSON,
		}
	}
	req.AllowedOrigins = args.AllowedOrigins

	resp, err := c.Commodore.SetPlaybackPolicy(ctx, req)
	if err != nil {
		logger.WithError(err).Warn("set_playback_policy failed")
		return toolError(fmt.Sprintf("set playback policy: %v", err))
	}
	return toolSuccess(playbackPolicyResult(resp))
}

func handleClearPlaybackPolicy(ctx context.Context, args ClearPlaybackPolicyInput, c *clients.ServiceClients, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	if result, meta, err := requireConfirmation(args.Confirm, "CLEAR PLAYBACK POLICY"); result != nil || meta != nil || err != nil {
		return result, meta, err
	}
	if vErr := validatePlaybackTarget(args.StreamID, args.VodAssetID, args.ClipID, args.DvrRecordingID, args.ApplyToExistingMedia); vErr != nil {
		return toolError(vErr.Error())
	}
	resp, err := c.Commodore.SetPlaybackPolicy(ctx, &commodorepb.SetPlaybackPolicyRequest{
		StreamId:             args.StreamID,
		VodAssetId:           args.VodAssetID,
		ClipId:               args.ClipID,
		DvrRecordingId:       args.DvrRecordingID,
		ApplyToExistingMedia: args.ApplyToExistingMedia,
		Type:                 "public",
	})
	if err != nil {
		logger.WithError(err).Warn("clear_playback_policy failed")
		return toolError(fmt.Sprintf("clear playback policy: %v", err))
	}
	return toolSuccess(playbackPolicyResult(resp))
}

// ===== helpers =====

func playbackPolicyResult(resp *commodorepb.SetPlaybackPolicyResponse) PlaybackPolicyResult {
	return PlaybackPolicyResult{
		StreamID:       resp.GetStreamId(),
		VodAssetID:     resp.GetVodAssetId(),
		ClipID:         resp.GetClipId(),
		DvrRecordingID: resp.GetDvrRecordingId(),
		RequiresAuth:   resp.GetRequiresAuth(),
	}
}

func validatePlaybackTarget(streamID, vodAssetID, clipID, dvrRecordingID string, applyToExisting bool) error {
	count := 0
	for _, v := range []string{streamID, vodAssetID, clipID, dvrRecordingID} {
		if v != "" {
			count++
		}
	}
	if count != 1 {
		return fmt.Errorf("exactly one of stream_id, vod_asset_id, clip_id, or dvr_recording_id is required")
	}
	if applyToExisting && streamID == "" {
		return fmt.Errorf("apply_to_existing_media requires stream_id")
	}
	return nil
}

func signingKeyToResult(k *commodorepb.SigningKey) SigningKeyResult {
	if k == nil {
		return SigningKeyResult{}
	}
	return SigningKeyResult{
		ID:           k.GetId(),
		Kid:          k.GetKid(),
		Name:         k.GetName(),
		Algorithm:    k.GetAlgorithm(),
		PublicKeyPEM: k.GetPublicKeyPem(),
		Status:       k.GetStatus(),
		CreatedAt:    k.GetCreatedAt(),
		LastUsedAt:   k.GetLastUsedAt(),
		RevokedAt:    k.GetRevokedAt(),
	}
}
