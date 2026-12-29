package grpc

import (
	"context"
	"net/url"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/customeraddress"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// customerAddressRule is what one kind of customer-supplied address must pass
// before Commodore stores it. The blocklist applies to every kind.
type customerAddressRule struct {
	// verifiedAction names what the account must be verified for. A kind open
	// to unverified accounts leaves it empty and says why in openToUnverified.
	verifiedAction   grpcutil.VerifiedAction
	openToUnverified string
	// blocklistPoint is the kind's label in the blocklist refusal metric.
	blocklistPoint string
	// parse checks the form without a lookup and returns the form to store.
	parse func(s *CommodoreServer, raw string) (string, error)
	// resolve looks the host up and checks its addresses. A kind without it is
	// checked by the edge that connects.
	resolve func(s *CommodoreServer, ctx context.Context, address string) error
}

// customerAddressRules holds a rule for every kind Commodore stores.
var customerAddressRules = map[customeraddress.Kind]customerAddressRule{
	customeraddress.VideoImport: {
		verifiedAction: grpcutil.VerifiedImport,
		blocklistPoint: blocklistPointVideoImport,
		parse: func(_ *CommodoreServer, raw string) (string, error) {
			source, err := parseVODImportSource(raw)
			if err != nil {
				return "", status.Errorf(codes.InvalidArgument, "invalid import URL: %v", err)
			}
			return source.String(), nil
		},
		resolve: func(s *CommodoreServer, ctx context.Context, address string) error {
			source, err := url.Parse(address)
			if err != nil {
				return status.Error(codes.InvalidArgument, "invalid import URL: url does not parse")
			}
			if err := validatePublicDestinationHost(ctx, s.importDestinationPolicy, source); err != nil {
				return s.refusedAddress(customeraddress.VideoImport, "invalid import URL", address, err)
			}
			return nil
		},
	},
	customeraddress.PullSource: {
		verifiedAction: grpcutil.VerifiedPullSource,
		blocklistPoint: blocklistPointPullSource,
		parse: func(_ *CommodoreServer, raw string) (string, error) {
			uri, err := normalizeSourceURI(raw)
			if err != nil {
				return "", err
			}
			_, err = classifyPullSourceURI(uri)
			return uri, err
		},
	},
	customeraddress.PushTarget: {
		verifiedAction: grpcutil.VerifiedRestream,
		blocklistPoint: blocklistPointPushTarget,
		parse: func(s *CommodoreServer, raw string) (string, error) {
			uri, err := normalizeTargetURI(raw)
			if err != nil {
				return "", err
			}
			if err := validatePushTargetURIWithPolicy(uri, s.destinationPolicy); err != nil {
				return "", status.Errorf(codes.InvalidArgument, "invalid target_uri: %v", err)
			}
			return uri, nil
		},
	},
	customeraddress.PlaybackWebhook: {
		openToUnverified: "an integration is built and tested before the account is verified, and the webhook only decides who may watch",
		blocklistPoint:   blocklistPointPlaybackWebhook,
		parse:            func(_ *CommodoreServer, raw string) (string, error) { return strings.TrimSpace(raw), nil },
		resolve: func(s *CommodoreServer, ctx context.Context, address string) error {
			if err := validateWebhookURL(ctx, s.webhookDestinationPolicy, address); err != nil {
				return s.refusedAddress(customeraddress.PlaybackWebhook, "invalid webhook url", address, err)
			}
			return nil
		},
	},
}

// admitCustomerAddress admits an address the platform will connect to for a
// tenant and returns the form to store. Every handler that stores such an
// address calls it. The lookup comes last, so an account or host that is
// refused cannot make the platform resolve a name. An account whose trust
// level cannot be read and a blocklist that cannot be read refuse the address
// with Unavailable. A refusal is logged with the host only: the rest of the
// address can carry a stream key.
func (s *CommodoreServer) admitCustomerAddress(ctx context.Context, tenantID string, kind customeraddress.Kind, raw string) (string, error) {
	address, err := s.checkCustomerAddress(ctx, tenantID, kind, raw)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID, "kind": kind, "host": blocklist.URIHost(raw), "code": status.Code(err).String(),
		}).Info("Refused a customer-supplied address")
	}
	return address, err
}

func (s *CommodoreServer) checkCustomerAddress(ctx context.Context, tenantID string, kind customeraddress.Kind, raw string) (string, error) {
	rule, ok := customerAddressRules[kind]
	if !ok {
		s.logger.WithField("kind", kind).Error("Refused an address of a kind without a rule")
		return "", status.Error(codes.Internal, "address cannot be checked")
	}
	address, err := rule.parse(s, raw)
	if err != nil {
		return "", err
	}
	if err := s.requireVerifiedForAddress(ctx, tenantID, kind); err != nil {
		return "", err
	}
	if err := s.refuseBlockedTargetURI(ctx, rule.blocklistPoint, address); err != nil {
		return "", err
	}
	if rule.resolve != nil {
		if err := rule.resolve(s, ctx, address); err != nil {
			return "", err
		}
	}
	return address, nil
}

// requireVerifiedForAddress applies the kind's account rule alone, for a
// request that puts a stored address to use without giving one.
func (s *CommodoreServer) requireVerifiedForAddress(ctx context.Context, tenantID string, kind customeraddress.Kind) error {
	action := customerAddressRules[kind].verifiedAction
	if action == "" {
		return nil
	}
	return s.requireVerifiedAccount(ctx, tenantID, action)
}

// refusedAddress returns the refusal of an address whose host failed its
// lookup or resolves to a refused address. The resolver's answer names the
// platform's DNS server, so it is logged and not returned.
func (s *CommodoreServer) refusedAddress(kind customeraddress.Kind, label, address string, err error) error {
	if cause := restream.ResolutionCause(err); cause != nil {
		s.logger.WithError(cause).WithFields(logging.Fields{
			"kind": kind, "host": blocklist.URIHost(address),
		}).Warn("Customer-supplied host could not be resolved")
	}
	return status.Errorf(codes.InvalidArgument, "%s: %v", label, err)
}
