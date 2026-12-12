package control

import (
	"net"
	"strings"

	"frameworks/api_sidecar/internal/hostprofile"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// handleHostProfile spools the host profile Foghorn sent for the helper. The
// next node report carries the outcome.
func handleHostProfile(logger logging.Logger, profile *ipcpb.EdgeHostProfile) {
	changed, err := hostprofile.HandleProfile(profile, hostProfileCheckName())
	fields := logging.Fields{"revision": profile.GetRevision(), "spooled": changed}
	if err != nil {
		logWithoutWaiting(logger, func() { logger.WithFields(fields).WithError(err).Warn("Host profile from Foghorn not spooled") })
		return
	}
	if changed {
		logWithoutWaiting(logger, func() {
			logger.WithFields(fields).Info("Handed the host profile from Foghorn to the host profile helper")
		})
	}
}

// hostProfileCheckName is the name the helper resolves around a resolver
// restart: the host of the first configured Foghorn address, the name this
// node must keep resolving to reconnect. An address that is an IP gives no
// name, and the helper then only checks that the resolver is active.
func hostProfileCheckName() string {
	cfg := currentConfig
	if cfg == nil {
		return ""
	}
	addrs := parseControlAddrs(cfg.FoghornControlAddr)
	if len(addrs) == 0 {
		return ""
	}
	host := addrs[0]
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" || net.ParseIP(host) != nil {
		return ""
	}
	return host
}
