package grpcutil

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/credentials"
)

// clientCertRotationCheckInterval is how often a connection that presented a
// client leaf compares it with the leaf files on disk. It bounds how long a
// connection keeps presenting a replaced leaf, so it must stay well below the
// time between a leaf's renewal and its expiry.
var clientCertRotationCheckInterval = 15 * time.Second

// rotatingClientCredentials presents the current client leaf on every
// handshake and closes a connection once the leaf it presented is no longer
// the one on disk. A server sees the caller's leaf only from the handshake,
// and gRPC keeps a healthy connection open indefinitely, so without the close
// a renewed leaf would never reach a peer and a peer that verifies the caller
// on every call (Foghorn federation) refuses it once the old leaf expires.
// gRPC then dials a fresh connection that presents the renewed leaf.
type rotatingClientCredentials struct {
	base          *tls.Config
	reloader      *serverCertificateReloader
	checkInterval time.Duration
}

func newRotatingClientCredentials(base *tls.Config, reloader *serverCertificateReloader) *rotatingClientCredentials {
	base = base.Clone()
	base.GetClientCertificate = nil
	return &rotatingClientCredentials{base: base, reloader: reloader, checkInterval: clientCertRotationCheckInterval}
}

func (c *rotatingClientCredentials) ClientHandshake(ctx context.Context, authority string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	var presented atomic.Pointer[tls.Certificate]
	cfg := c.base.Clone()
	cfg.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		cert, err := c.reloader.getClientCertificate(info)
		if err == nil {
			presented.Store(cert)
		}
		return cert, err
	}
	conn, authInfo, err := credentials.NewTLS(cfg).ClientHandshake(ctx, authority, rawConn)
	if err != nil {
		return nil, nil, err
	}
	leaf := presented.Load()
	if leaf == nil {
		// The server requested no certificate, so no leaf can go stale here.
		return conn, authInfo, nil
	}
	return newLeafBoundConn(conn, c.reloader, leaf, c.checkInterval), authInfo, nil
}

func (c *rotatingClientCredentials) ServerHandshake(rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return credentials.NewTLS(c.base).ServerHandshake(rawConn)
}

func (c *rotatingClientCredentials) Info() credentials.ProtocolInfo {
	return credentials.NewTLS(c.base).Info()
}

func (c *rotatingClientCredentials) Clone() credentials.TransportCredentials {
	clone := newRotatingClientCredentials(c.base, c.reloader)
	clone.checkInterval = c.checkInterval
	return clone
}

//nolint:staticcheck // OverrideServerName is part of credentials.TransportCredentials.
func (c *rotatingClientCredentials) OverrideServerName(serverNameOverride string) error {
	c.base.ServerName = serverNameOverride
	return nil
}

// leafBoundConn is a client connection that closes itself once the leaf files
// no longer hold the leaf its handshake presented.
type leafBoundConn struct {
	net.Conn
	closeOnce sync.Once
	done      chan struct{}
}

func newLeafBoundConn(conn net.Conn, reloader *serverCertificateReloader, presented *tls.Certificate, checkInterval time.Duration) *leafBoundConn {
	c := &leafBoundConn{Conn: conn, done: make(chan struct{})}
	go c.closeWhenLeafReplaced(reloader, presented, checkInterval)
	return c
}

func (c *leafBoundConn) closeWhenLeafReplaced(reloader *serverCertificateReloader, presented *tls.Certificate, checkInterval time.Duration) {
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			// A leaf that cannot be read leaves the connection alone: the
			// next handshake could not present anything newer.
			current, err := reloader.current()
			if err == nil && current != presented {
				_ = c.Close()
				return
			}
		}
	}
}

func (c *leafBoundConn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.Conn.Close()
}
