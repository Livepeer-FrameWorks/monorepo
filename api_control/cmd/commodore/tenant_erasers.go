package main

import (
	"context"
	"strings"
	"time"

	"frameworks/api_control/internal/appconfig"
	commodoregrpc "frameworks/api_control/internal/grpc"

	erasureclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/listmonk"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
)

// tenantErasureTimeout bounds one erase call, which deletes for a bounded time
// and then counts every table of the service.
const tenantErasureTimeout = 2 * time.Minute

// newTenantErasers connects to the services that erase their part of a closed
// account. A service without an address is left out, and erasure requests then
// report it as not erased.
func newTenantErasers(cfg *appconfig.Commodore, logger logging.Logger) (map[string]commodoregrpc.TenantEraser, map[string]*erasureclient.GRPCClient, func()) {
	erasers := map[string]commodoregrpc.TenantEraser{}
	clients := map[string]*erasureclient.GRPCClient{}
	for _, service := range []struct{ name, addr, serverName string }{
		{"quartermaster", cfg.QuartermasterGRPCAddr, cfg.QuartermasterGRPCTLSServerName},
		{"purser", cfg.PurserGRPCAddr, cfg.PurserGRPCTLSServerName},
		{"navigator", cfg.NavigatorGRPCAddr, cfg.NavigatorGRPCTLSServerName},
		{"periscope-query", cfg.PeriscopeGRPCAddr, ""},
		{"skipper", cfg.SkipperGRPCAddr, ""},
		{"lookout", cfg.LookoutGRPCAddr, ""},
		{"bosun", cfg.BosunGRPCAddr, ""},
		{deckhand, cfg.DeckhandGRPCAddr, ""},
	} {
		if service.addr == "" {
			continue
		}
		client, err := erasureclient.NewGRPCClient(erasureclient.GRPCConfig{
			Service: service.name, GRPCAddr: service.addr, ServerName: service.serverName, Timeout: tenantErasureTimeout, Logger: logger,
			ServiceToken: cfg.ServiceToken, AllowInsecure: cfg.AllowInsecure, CACertFile: cfg.CAPath,
		})
		if err != nil {
			logger.WithError(err).WithField("service", service.name).Warn("Account erasure cannot reach a service")
			continue
		}
		clients[service.name] = client
		erasers[service.name] = client
	}
	if cfg.NetworkObserverURL != "" {
		client, err := erasureclient.NewHTTPClient(erasureclient.HTTPConfig{
			BaseURL: cfg.NetworkObserverURL, ServiceToken: cfg.ServiceToken, Timeout: tenantErasureTimeout,
			AllowInsecure: cfg.AllowInsecure, CACertFile: cfg.CAPath, ServerName: networkobserver.InternalServerName,
		})
		if err != nil {
			logger.WithError(err).WithField("service", "network-observer").Warn("Account erasure cannot reach a service")
		} else {
			erasers["network-observer"] = client
		}
	}
	return erasers, clients, func() {
		for _, client := range clients {
			_ = client.Close()
		}
	}
}

// deckhand stores nothing itself and gives access to Chatwoot.
const deckhand = "deckhand"

// newTenantOutsideErasers names what erases an account in each outside system.
// Purser, Navigator and Deckhand hold the access to theirs, and Skipper and
// Lookout know which of theirs are configured. A system without its service
// needs an operator's confirmation.
func newTenantOutsideErasers(cfg *appconfig.Commodore, clients map[string]*erasureclient.GRPCClient, subscribers *listmonk.Client, logger logging.Logger) map[string]commodoregrpc.TenantOutsideEraser {
	erasers := map[string]commodoregrpc.TenantOutsideEraser{}
	for system, service := range map[string]string{
		"stripe": "purser", "mollie": "purser", "dns providers": "navigator", "certificate authorities": "navigator", "chatwoot": deckhand,
		"language models": "skipper", "search providers": "skipper", "operator notifications": "lookout",
	} {
		client := clients[service]
		if client == nil {
			continue
		}
		erasers[system] = func(ctx context.Context, requestID, tenantID string, addresses []string) (*erasurepb.EraseTenantDataResponse, error) {
			return client.EraseOutsideSystem(ctx, requestID, tenantID, system, addresses)
		}
	}
	if cfg.DeckhandGRPCAddr == "" {
		erasers["chatwoot"] = commodoregrpc.OutsideSystemNotInUse
	}
	erasers["listmonk"] = commodoregrpc.OutsideSystem(newsletterEraser(cfg.ListmonkURL != "", subscribers))
	erasers["email provider"] = commodoregrpc.OutsideSystem(sentMailEraser(cfg, logger))
	return erasers
}

type subscriberDeleter interface {
	DeleteSubscriber(ctx context.Context, email string) (bool, error)
}

func newsletterEraser(configured bool, subscribers *listmonk.Client) erasureserver.OutsideEraser {
	if subscribers == nil {
		return func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
			if configured {
				return erasureserver.OutsideResult{NeedsConfirmation: true, Unconfirmed: []string{"newsletter subscribers in Listmonk, because Commodore has an address of it but no credentials"}}, nil
			}
			return erasureserver.OutsideResult{NotApplicable: true}, nil
		}
	}
	return eraseSubscribers(subscribers)
}

func eraseSubscribers(subscribers subscriberDeleter) erasureserver.OutsideEraser {
	return func(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		var result erasureserver.OutsideResult
		for _, address := range request.Emails {
			deleted, err := subscribers.DeleteSubscriber(ctx, address)
			if err != nil {
				return result, email.RedactAddressInError(err, address)
			}
			if deleted {
				result.Deleted++
			}
		}
		return result, nil
	}
}

type sentMailDeleter interface {
	DeleteSent(ctx context.Context, fromDomain, address string) (int64, error)
}

// sentMailEraser deletes the mail that the services sent to the account. Every
// service sends from an address of the same domain.
func sentMailEraser(cfg *appconfig.Commodore, logger logging.Logger) erasureserver.OutsideEraser {
	if cfg.EmailJMAPSessionURL != "" && cfg.EmailJMAPToken != "" {
		mailbox, err := email.NewMailbox(cfg.EmailJMAPSessionURL, cfg.EmailJMAPToken)
		if err == nil {
			_, domain, _ := strings.Cut(cfg.FromEmail, "@")
			return eraseSentMail(mailbox, domain)
		}
		logger.WithError(err).Error("EMAIL_JMAP_SESSION_URL cannot be used; mail of erased accounts stays at the provider")
	}
	return func(context.Context, erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		if cfg.SMTPHost == "" {
			return erasureserver.OutsideResult{NotApplicable: true}, nil
		}
		return erasureserver.OutsideResult{NeedsConfirmation: true, Unconfirmed: []string{"copies of sent mail at the mail provider, because SMTP offers no way to delete them; delete them there or set EMAIL_JMAP_SESSION_URL and EMAIL_JMAP_TOKEN"}}, nil
	}
}

func eraseSentMail(mailbox sentMailDeleter, fromDomain string) erasureserver.OutsideEraser {
	return func(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
		result := erasureserver.OutsideResult{Kept: []string{"mail in the recipients' own mailboxes"}}
		for _, address := range request.Emails {
			deleted, err := mailbox.DeleteSent(ctx, fromDomain, address)
			result.Deleted += deleted
			if err != nil {
				return result, err
			}
		}
		return result, nil
	}
}

// tenantAddressSources are the services that say which accounts use an address.
func tenantAddressSources(clients map[string]*erasureclient.GRPCClient) map[string]commodoregrpc.TenantAddressSource {
	sources := map[string]commodoregrpc.TenantAddressSource{}
	for service, client := range clients {
		sources[service] = client
	}
	return sources
}
