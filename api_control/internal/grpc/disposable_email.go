package grpc

import (
	"context"
	"net/http"
	"time"

	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
)

const (
	disposableRefreshInterval = 24 * time.Hour
	disposableRefreshRetry    = time.Hour
	disposableRefreshTimeout  = time.Minute
)

// isDisposableEmail reports whether an address offered for a new account or a
// new link is at a disposable-mail provider, by its domain or its mail server.
func (s *CommodoreServer) isDisposableEmail(ctx context.Context, email string) bool {
	if s.disposableDomains.Contains(email) {
		return true
	}
	return s.lookupMX != nil && emailpkg.UsesDisposableMailServer(ctx, s.lookupMX, email)
}

// runDisposableDomainRefresh keeps the disposable-mail domains current until
// shutdown. Every replica holds its own copy.
func (s *CommodoreServer) runDisposableDomainRefresh(ctx context.Context) {
	client := &http.Client{Timeout: disposableRefreshTimeout}
	for {
		wait := disposableRefreshInterval
		if err := s.disposableDomains.Refresh(ctx, client); err != nil && ctx.Err() == nil {
			s.logger.WithError(err).Warn("Refresh disposable mail domains; the last good lists stay in use")
			wait = disposableRefreshRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
