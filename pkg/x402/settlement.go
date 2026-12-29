package x402

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"

	"github.com/google/uuid"
)

const (
	ResourceKindViewer  = "viewer"
	ResourceKindStream  = "stream"
	ResourceKindClip    = "clip"
	ResourceKindDVR     = "dvr"
	ResourceKindVOD     = "vod"
	ResourceKindGraphQL = "graphql"
)

const (
	ErrInvalidPayment         = "invalid_payment"
	ErrAuthRequired           = "auth_required"
	ErrTargetMismatch         = "target_mismatch"
	ErrResourceNotFound       = "resource_not_found"
	ErrInvalidResource        = "invalid_resource"
	ErrResolverUnavailable    = "resolver_unavailable"
	ErrVerificationFailed     = "verification_failed"
	ErrBillingDetailsRequired = "billing_details_required"
	ErrAuthOnly               = "auth_only"
	ErrSettlementFailed       = "settlement_failed"
	ErrSettlementPending      = "settlement_pending"
)

type SettlementError struct {
	Code         string
	PublicCode   string
	Message      string
	ResourceType string
	ResourceID   string
	TxHash       string
	Network      string
}

func (e *SettlementError) Error() string {
	return e.Message
}

func (e *SettlementError) MachineCode() string {
	if e == nil {
		return "X402_PAYMENT_FAILED"
	}
	if strings.TrimSpace(e.PublicCode) != "" {
		return e.PublicCode
	}
	switch e.Code {
	case ErrInvalidPayment:
		return "INVALID_X402_PAYMENT"
	case ErrAuthRequired:
		return "AUTH_REQUIRED"
	case ErrTargetMismatch:
		return "X402_TARGET_MISMATCH"
	case ErrResourceNotFound:
		return "X402_RESOURCE_NOT_FOUND"
	case ErrInvalidResource:
		return "INVALID_X402_RESOURCE"
	case ErrResolverUnavailable:
		return "X402_RESOLVER_UNAVAILABLE"
	case ErrVerificationFailed:
		return "X402_VERIFICATION_FAILED"
	case ErrBillingDetailsRequired:
		return "BILLING_DETAILS_REQUIRED"
	case ErrAuthOnly:
		return "X402_AUTH_ONLY_UNSUPPORTED"
	case ErrSettlementPending:
		return "SETTLEMENT_PENDING"
	case ErrSettlementFailed:
		return "X402_SETTLEMENT_FAILED"
	default:
		return "X402_PAYMENT_FAILED"
	}
}

type PurserClient interface {
	VerifyX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.VerifyX402PaymentResponse, error)
	SettleX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.SettleX402PaymentResponse, error)
}

type CommodoreClient interface {
	ResolvePlaybackID(ctx context.Context, playbackID string) (*commodorepb.ResolvePlaybackIDResponse, error)
	ResolveArtifactPlaybackID(ctx context.Context, playbackID string) (*commodorepb.ResolveArtifactPlaybackIDResponse, error)
	ResolveChapterPlaybackID(ctx context.Context, playbackID string) (*commodorepb.ResolveChapterPlaybackIDResponse, error)
	ResolveClipHash(ctx context.Context, clipHash string) (*commodorepb.ResolveClipHashResponse, error)
	ResolveDVRHash(ctx context.Context, dvrHash string) (*commodorepb.ResolveDVRHashResponse, error)
	ResolveIdentifier(ctx context.Context, identifier string) (*commodorepb.ResolveIdentifierResponse, error)
	ResolveVodID(ctx context.Context, vodID string) (*commodorepb.ResolveVodIDResponse, error)
	ValidateStreamKeyAsService(ctx context.Context, streamKey string) (*commodorepb.ValidateStreamKeyResponse, error)
}

type ResourceResolution struct {
	Resource string
	Kind     string
	TenantID string
	Resolved bool
}

type SettlementOptions struct {
	PaymentHeader          string
	Payload                *x402pb.X402PaymentPayload
	Resource               string
	AuthTenantID           string
	ClientIP               string
	Purser                 PurserClient
	Commodore              CommodoreClient
	AllowUnresolvedCreator bool
	Logger                 logging.Logger
	Resolution             *ResourceResolution
	AuthorizeTarget        func(context.Context, string, string) error
}

type SettlementResult struct {
	TargetTenantID string
	Resource       string
	ResourceKind   string
	Verify         *purserpb.VerifyX402PaymentResponse
	Settle         *purserpb.SettleX402PaymentResponse
	PayerAddress   string
	X402Version    int32
	Network        string
	QuoteID        string
}

func IsAuthOnlyPayment(payload *x402pb.X402PaymentPayload) bool {
	if payload == nil || payload.Payload == nil || payload.Payload.Authorization == nil {
		return false
	}
	value := strings.TrimSpace(payload.Payload.Authorization.Value)
	if value == "" {
		return false
	}
	amount, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return false
	}
	return amount.Sign() == 0
}

// purserRefusal maps a failed Purser call. Only a tenant paying for itself is
// told that its account is suspended; a viewer pays into the content owner's
// account and gets the plain failure.
func purserRefusal(err error, kind, code, message string) *SettlementError {
	if kind != ResourceKindViewer && grpcutil.IsAccountSuspended(err) {
		return &SettlementError{Code: code, PublicCode: grpcutil.AccountSuspendedReason, Message: refusal.Suspended().Message}
	}
	return &SettlementError{Code: code, Message: message}
}

func SettleX402Payment(ctx context.Context, opts SettlementOptions) (*SettlementResult, *SettlementError) {
	if opts.Purser == nil {
		return nil, &SettlementError{Code: ErrSettlementFailed, Message: "x402 settlement unavailable"}
	}

	payload := opts.Payload
	if payload == nil {
		if opts.PaymentHeader == "" {
			return nil, &SettlementError{Code: ErrInvalidPayment, Message: "payment is required"}
		}
		var err error
		payload, err = ParsePaymentHeader(opts.PaymentHeader)
		if err != nil {
			return nil, &SettlementError{Code: ErrInvalidPayment, Message: "invalid x402 payment signature"}
		}
	}

	if IsAuthOnlyPayment(payload) {
		return nil, &SettlementError{Code: ErrAuthOnly, Message: "auth-only payments cannot be used for settlement"}
	}

	resource := strings.TrimSpace(opts.Resource)
	allowUnresolvedCreator := opts.AllowUnresolvedCreator && unresolvedCreatorResource(resource)
	resolution := opts.Resolution
	if resolution == nil && resource != "" {
		var err *SettlementError
		resolution, err = ResolveResource(ctx, resource, opts.Commodore)
		if err != nil {
			if allowUnresolvedCreator && opts.AuthTenantID != "" && err.Code == ErrResourceNotFound {
				resolution = &ResourceResolution{
					Resource: resource,
					Kind:     ResourceKindGraphQL,
					TenantID: "",
					Resolved: false,
				}
			} else {
				return nil, canonicalResourceResolutionError(resource, err)
			}
		}
	}

	kind := ResourceKindGraphQL
	targetTenantID := ""
	if resolution != nil {
		kind = resolution.Kind
	}

	if resource == "" {
		if opts.AuthTenantID == "" {
			return nil, &SettlementError{Code: ErrAuthRequired, Message: "resource is required for non-zero payments when no authenticated tenant is present"}
		}
		targetTenantID = opts.AuthTenantID
	} else if kind == ResourceKindViewer {
		if resolution == nil || !resolution.Resolved || resolution.TenantID == "" {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: "playback resource not found", ResourceType: "Viewer", ResourceID: resource}
		}
		targetTenantID = resolution.TenantID
	} else {
		if opts.AuthTenantID == "" {
			return nil, &SettlementError{Code: ErrAuthRequired, Message: "authentication required for non-viewer payments"}
		}
		if resolution != nil && resolution.Resolved && resolution.TenantID != "" && resolution.TenantID != opts.AuthTenantID {
			// Stream keys and other private identifiers are resolved with service
			// authority. Collapse cross-tenant hits into the same public result as
			// a miss so settlement cannot be used as a validity oracle.
			return nil, canonicalPrivateResourceMiss()
		}
		if resolution != nil && !resolution.Resolved && !allowUnresolvedCreator {
			return nil, canonicalPrivateResourceMiss()
		}
		targetTenantID = opts.AuthTenantID
	}
	if opts.AuthorizeTarget != nil {
		if err := opts.AuthorizeTarget(ctx, kind, targetTenantID); err != nil {
			return nil, &SettlementError{Code: ErrAuthRequired, Message: err.Error()}
		}
	}

	verifyCtx, cancelVerify := context.WithTimeout(ctx, 10*time.Second)
	defer cancelVerify()

	verifyResp, err := opts.Purser.VerifyX402Payment(verifyCtx, targetTenantID, payload, opts.ClientIP)
	if err != nil {
		if opts.Logger != nil {
			opts.Logger.WithError(err).Warn("x402 payment verification failed")
		}
		return nil, purserRefusal(err, kind, ErrVerificationFailed, "payment verification failed")
	}
	if verifyResp == nil || !verifyResp.Valid {
		msg := "payment verification failed"
		if verifyResp != nil && verifyResp.Error != "" {
			msg = verifyResp.Error
		}
		return nil, &SettlementError{Code: ErrVerificationFailed, Message: msg}
	}
	if verifyResp.RequiresBillingDetails {
		return nil, &SettlementError{Code: ErrBillingDetailsRequired, Message: "billing details required for this payment"}
	}
	if verifyResp.IsAuthOnly {
		return nil, &SettlementError{Code: ErrAuthOnly, Message: "auth-only payments cannot be used for settlement"}
	}

	// Purser's facilitator may consume its full 30-second provider budget.
	// Leave transport and durable-result handling headroom outside that call.
	settleCtx, cancelSettle := context.WithTimeout(ctx, 45*time.Second)
	defer cancelSettle()

	settleResp, err := opts.Purser.SettleX402Payment(settleCtx, targetTenantID, payload, opts.ClientIP)
	if err != nil {
		if opts.Logger != nil {
			opts.Logger.WithError(err).Warn("x402 payment settlement failed")
		}
		return nil, purserRefusal(err, kind, ErrSettlementFailed, "payment settlement failed")
	}
	if settleResp == nil || !settleResp.Success {
		msg := "payment settlement failed"
		if settleResp != nil && settleResp.Error != "" {
			msg = settleResp.Error
		}
		if settleResp != nil && settleResp.GetErrorCode() == "SETTLEMENT_PENDING" {
			return nil, &SettlementError{
				Code: ErrSettlementPending, Message: msg,
				TxHash: settleResp.GetTxHash(), Network: settleResp.GetNetwork(),
			}
		}
		return nil, &SettlementError{
			Code: ErrSettlementFailed, PublicCode: settleResp.GetErrorCode(), Message: msg,
			TxHash: settleResp.GetTxHash(), Network: settleResp.GetNetwork(),
		}
	}
	if settleResp.IsAuthOnly {
		return nil, &SettlementError{Code: ErrAuthOnly, Message: "auth-only payments cannot be used for settlement"}
	}

	payerAddress := ""
	if settleResp.PayerAddress != "" {
		payerAddress = settleResp.PayerAddress
	} else if verifyResp.PayerAddress != "" {
		payerAddress = verifyResp.PayerAddress
	} else if payload.Payload != nil && payload.Payload.Authorization != nil {
		payerAddress = payload.Payload.Authorization.From
	}

	return &SettlementResult{
		TargetTenantID: targetTenantID,
		Resource:       resource,
		ResourceKind:   kind,
		Verify:         verifyResp,
		Settle:         settleResp,
		PayerAddress:   payerAddress,
		X402Version:    payload.GetX402Version(),
		Network:        payload.GetNetwork(),
		QuoteID:        payload.GetQuoteId(),
	}, nil
}

// unresolvedCreatorResource is deliberately limited to operation identifiers.
// Private media identifiers must resolve to an owner before settlement; treating
// a missing stream, clip, DVR, or VOD as a creator operation exposes whether the
// identifier exists in another tenant.
func unresolvedCreatorResource(resource string) bool {
	resource = strings.ToLower(strings.TrimSpace(resource))
	return strings.HasPrefix(resource, "graphql://") || strings.HasPrefix(resource, "mcp://")
}

func ResolveResource(ctx context.Context, resource string, commodore CommodoreClient) (*ResourceResolution, *SettlementError) {
	raw := strings.TrimSpace(resource)
	if raw == "" {
		return nil, &SettlementError{Code: ErrInvalidResource, Message: "resource is required"}
	}

	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "mcp://") {
		raw = "graphql://" + strings.TrimSpace(raw[len("mcp://"):])
		lower = strings.ToLower(raw)
	}

	if strings.HasPrefix(lower, "graphql://") {
		return &ResourceResolution{
			Resource: "graphql://" + strings.TrimSpace(raw[len("graphql://"):]),
			Kind:     ResourceKindGraphQL,
			TenantID: "",
			Resolved: false,
		}, nil
	}

	if strings.HasPrefix(lower, "playback:") {
		raw = strings.TrimSpace(raw[len("playback:"):])
		lower = "viewer://"
	} else if strings.HasPrefix(lower, "viewer://") {
		raw = strings.TrimSpace(raw[len("viewer://"):])
		lower = "viewer://"
	} else if strings.HasPrefix(lower, "stream://") {
		raw = strings.TrimSpace(raw[len("stream://"):])
		lower = "stream://"
	} else if strings.HasPrefix(lower, "clip://") {
		raw = strings.TrimSpace(raw[len("clip://"):])
		lower = "clip://"
	} else if strings.HasPrefix(lower, "dvr://") {
		raw = strings.TrimSpace(raw[len("dvr://"):])
		lower = "dvr://"
	} else if strings.HasPrefix(lower, "vod://") {
		raw = strings.TrimSpace(raw[len("vod://"):])
		lower = "vod://"
	} else if strings.HasPrefix(lower, "ingest:") {
		key := strings.TrimSpace(raw[len("ingest:"):])
		if key == "" {
			return nil, &SettlementError{Code: ErrInvalidResource, Message: "ingest resource missing stream key"}
		}
		if commodore == nil {
			return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "ingest resolver unavailable"}
		}
		ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		resp, err := commodore.ValidateStreamKeyAsService(ctxTimeout, key)
		if err != nil {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: "invalid stream key", ResourceType: "Stream"}
		}
		if resp == nil || !resp.Valid {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: "invalid stream key", ResourceType: "Stream"}
		}
		return &ResourceResolution{
			Resource: "stream://" + strings.TrimSpace(resp.StreamId),
			Kind:     ResourceKindStream,
			TenantID: resp.TenantId,
			Resolved: resp.TenantId != "",
		}, nil
	} else if strings.HasPrefix(lower, "stream:") {
		raw = strings.TrimSpace(raw[len("stream:"):])
		lower = "stream://"
	} else if strings.HasPrefix(lower, "streams://") {
		raw = strings.TrimSpace(raw[len("streams://"):])
		lower = "stream://"
	} else if strings.HasPrefix(lower, "vod:") {
		raw = strings.TrimSpace(raw[len("vod:"):])
		lower = "vod://"
	}

	raw = strings.TrimSuffix(raw, "/health")

	switch {
	case strings.HasPrefix(lower, "viewer://"):
		if commodore == nil {
			return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "playback resolver unavailable"}
		}
		ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if resp, err := commodore.ResolveArtifactPlaybackID(ctxTimeout, raw); err == nil && resp != nil && resp.Found && resp.TenantId != "" {
			return &ResourceResolution{
				Resource: "viewer://" + raw,
				Kind:     ResourceKindViewer,
				TenantID: resp.TenantId,
				Resolved: true,
			}, nil
		}
		if resp, err := commodore.ResolvePlaybackID(ctxTimeout, raw); err == nil && resp != nil && resp.TenantId != "" {
			return &ResourceResolution{
				Resource: "viewer://" + raw,
				Kind:     ResourceKindViewer,
				TenantID: resp.TenantId,
				Resolved: true,
			}, nil
		}
		// DVR chapter playback IDs are a distinct public playback_id class with
		// their own resolver (not covered by ResolveArtifactPlaybackID).
		if resp, err := commodore.ResolveChapterPlaybackID(ctxTimeout, raw); err == nil && resp != nil && resp.Found && resp.TenantId != "" {
			return &ResourceResolution{
				Resource: "viewer://" + raw,
				Kind:     ResourceKindViewer,
				TenantID: resp.TenantId,
				Resolved: true,
			}, nil
		}
		return nil, &SettlementError{Code: ErrResourceNotFound, Message: "playback resource not found", ResourceType: "Viewer", ResourceID: raw}

	case strings.HasPrefix(lower, "clip://"):
		if commodore == nil {
			return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "clip resolver unavailable"}
		}
		if typ, id, ok := globalid.Decode(raw); ok {
			if typ != globalid.TypeClip {
				return nil, &SettlementError{Code: ErrInvalidResource, Message: fmt.Sprintf("unsupported relay ID type: %s", typ)}
			}
			if _, err := uuid.Parse(id); err == nil {
				return nil, &SettlementError{Code: ErrInvalidResource, Message: "clip relay IDs are not supported for payment; use clip_hash"}
			}
			raw = id
		}
		ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		resp, err := commodore.ResolveClipHash(ctxTimeout, raw)
		if err != nil {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: fmt.Sprintf("failed to resolve clip hash: %v", err), ResourceType: "Clip", ResourceID: raw}
		}
		if resp != nil && resp.TenantId != "" {
			return &ResourceResolution{
				Resource: "clip://" + raw,
				Kind:     ResourceKindClip,
				TenantID: resp.TenantId,
				Resolved: true,
			}, nil
		}
		return nil, &SettlementError{Code: ErrResourceNotFound, Message: "clip resource not found", ResourceType: "Clip", ResourceID: raw}

	case strings.HasPrefix(lower, "dvr://"):
		if commodore == nil {
			return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "dvr resolver unavailable"}
		}
		ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		resp, err := commodore.ResolveDVRHash(ctxTimeout, raw)
		if err != nil {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: fmt.Sprintf("failed to resolve DVR hash: %v", err), ResourceType: "DVR", ResourceID: raw}
		}
		if resp != nil && resp.TenantId != "" {
			return &ResourceResolution{
				Resource: "dvr://" + raw,
				Kind:     ResourceKindDVR,
				TenantID: resp.TenantId,
				Resolved: true,
			}, nil
		}
		return nil, &SettlementError{Code: ErrResourceNotFound, Message: "DVR resource not found", ResourceType: "DVR", ResourceID: raw}

	case strings.HasPrefix(lower, "stream://"):
		if commodore == nil {
			return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "stream resolver unavailable"}
		}
		if typ, id, ok := globalid.Decode(raw); ok {
			if typ != globalid.TypeStream {
				return nil, &SettlementError{Code: ErrInvalidResource, Message: fmt.Sprintf("unsupported relay ID type: %s", typ)}
			}
			raw = id
		}
		ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		resp, err := commodore.ResolveIdentifier(ctxTimeout, raw)
		if err != nil {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: fmt.Sprintf("failed to resolve stream: %v", err), ResourceType: "Stream", ResourceID: raw}
		}
		if resp == nil || !resp.Found {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: "stream resource not found", ResourceType: "Stream", ResourceID: raw}
		}
		if resp.IdentifierType != "stream_id" {
			return nil, &SettlementError{Code: ErrInvalidResource, Message: "invalid stream identifier"}
		}
		return &ResourceResolution{
			Resource: "stream://" + raw,
			Kind:     ResourceKindStream,
			TenantID: resp.TenantId,
			Resolved: resp.TenantId != "",
		}, nil

	case strings.HasPrefix(lower, "vod://"):
		if commodore == nil {
			return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "VOD resolver unavailable"}
		}
		if typ, id, ok := globalid.Decode(raw); ok {
			if typ != globalid.TypeVodAsset {
				return nil, &SettlementError{Code: ErrInvalidResource, Message: fmt.Sprintf("unsupported relay ID type: %s", typ)}
			}
			raw = id
		}
		ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := uuid.Parse(raw); err == nil {
			vodResp, err := commodore.ResolveVodID(ctxTimeout, raw)
			if err != nil {
				return nil, &SettlementError{Code: ErrResourceNotFound, Message: fmt.Sprintf("failed to resolve VOD ID: %v", err), ResourceType: "VOD", ResourceID: raw}
			}
			if vodResp == nil || !vodResp.Found {
				return nil, &SettlementError{Code: ErrResourceNotFound, Message: "VOD asset not found", ResourceType: "VOD", ResourceID: raw}
			}
			return &ResourceResolution{
				Resource: "vod://" + raw,
				Kind:     ResourceKindVOD,
				TenantID: vodResp.TenantId,
				Resolved: vodResp.TenantId != "",
			}, nil
		}
		vodResp, err := commodore.ResolveIdentifier(ctxTimeout, raw)
		if err != nil {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: fmt.Sprintf("failed to resolve VOD hash: %v", err), ResourceType: "VOD", ResourceID: raw}
		}
		if vodResp == nil || !vodResp.Found {
			return nil, &SettlementError{Code: ErrResourceNotFound, Message: "VOD asset not found", ResourceType: "VOD", ResourceID: raw}
		}
		return &ResourceResolution{
			Resource: "vod://" + raw,
			Kind:     ResourceKindVOD,
			TenantID: vodResp.TenantId,
			Resolved: vodResp.TenantId != "",
		}, nil
	}

	if typ, id, ok := globalid.Decode(raw); ok {
		switch typ {
		case globalid.TypeStream:
			return ResolveResource(ctx, "stream://"+id, commodore)
		case globalid.TypeVodAsset:
			return ResolveResource(ctx, "vod://"+id, commodore)
		default:
			return nil, &SettlementError{Code: ErrInvalidResource, Message: fmt.Sprintf("unsupported relay ID type: %s", typ)}
		}
	}

	if commodore == nil {
		return nil, &SettlementError{Code: ErrResolverUnavailable, Message: "resource resolver unavailable"}
	}
	ctxTimeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := commodore.ResolveIdentifier(ctxTimeout, raw)
	if err != nil {
		return nil, &SettlementError{Code: ErrResourceNotFound, Message: "failed to resolve resource", ResourceType: "Resource"}
	}
	if resp != nil && resp.Found {
		if resp.IdentifierType == "stream" || strings.Contains(resp.IdentifierType, "internal_name") {
			return nil, &SettlementError{Code: ErrInvalidResource, Message: "internal routing identifiers are not accepted; use stream_id or artifact_hash"}
		}
		return &ResourceResolution{
			Resource: raw,
			Kind:     resp.IdentifierType,
			TenantID: resp.TenantId,
			Resolved: resp.TenantId != "",
		}, nil
	}

	streamResp, err := commodore.ValidateStreamKeyAsService(ctxTimeout, raw)
	if err == nil && streamResp != nil && streamResp.Valid {
		return &ResourceResolution{
			Resource: "stream://" + strings.TrimSpace(streamResp.StreamId),
			Kind:     ResourceKindStream,
			TenantID: streamResp.TenantId,
			Resolved: streamResp.TenantId != "",
		}, nil
	}

	// The fallback probes a bare value as a stream key. Do not echo that value
	// through a public settlement error even when identifier resolution failed.
	return nil, &SettlementError{Code: ErrResourceNotFound, Message: "resource not found", ResourceType: "Resource"}
}

func resolutionKindLabel(kind string) string {
	switch kind {
	case ResourceKindViewer:
		return "Viewer"
	case ResourceKindStream:
		return "Stream"
	case ResourceKindClip:
		return "Clip"
	case ResourceKindDVR:
		return "DVR"
	case ResourceKindVOD:
		return "VOD"
	default:
		return "Resource"
	}
}

func canonicalResourceResolutionError(resource string, err *SettlementError) *SettlementError {
	if err == nil || isViewerResource(resource) {
		return err
	}
	switch err.Code {
	case ErrResourceNotFound, ErrInvalidResource:
		return canonicalPrivateResourceMiss()
	default:
		return err
	}
}

func canonicalPrivateResourceMiss() *SettlementError {
	return &SettlementError{
		Code: ErrResourceNotFound, Message: "resource not found", ResourceType: "Resource",
	}
}

func isViewerResource(resource string) bool {
	lower := strings.ToLower(strings.TrimSpace(resource))
	return strings.HasPrefix(lower, "viewer://") || strings.HasPrefix(lower, "playback:")
}
