package main

import (
	"time"

	"frameworks/api_control/internal/appconfig"
	commodoregrpc "frameworks/api_control/internal/grpc"

	erasureclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// tenantErasureTimeout bounds one erase call, which deletes for a bounded time
// and then counts every table of the service.
const tenantErasureTimeout = 2 * time.Minute

// newTenantErasers connects to the services that erase their part of a closed
// account. A service without an address is left out, and erasure requests then
// report it as not erased.
func newTenantErasers(cfg *appconfig.Commodore, logger logging.Logger) (map[string]commodoregrpc.TenantEraser, func()) {
	erasers := map[string]commodoregrpc.TenantEraser{}
	var clients []*erasureclient.GRPCClient
	for _, service := range []struct{ name, addr, serverName string }{
		{"quartermaster", cfg.QuartermasterGRPCAddr, cfg.QuartermasterGRPCTLSServerName},
		{"purser", cfg.PurserGRPCAddr, cfg.PurserGRPCTLSServerName},
		{"navigator", cfg.NavigatorGRPCAddr, cfg.NavigatorGRPCTLSServerName},
		{"periscope-query", cfg.PeriscopeGRPCAddr, ""},
		{"skipper", cfg.SkipperGRPCAddr, ""},
		{"lookout", cfg.LookoutGRPCAddr, ""},
		{"bosun", cfg.BosunGRPCAddr, ""},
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
		clients = append(clients, client)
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
	return erasers, func() {
		for _, client := range clients {
			_ = client.Close()
		}
	}
}
