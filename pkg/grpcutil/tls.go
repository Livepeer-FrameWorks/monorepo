package grpcutil

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

type ServerTLSConfig struct {
	CertFile      string
	KeyFile       string
	AllowInsecure bool
	// RequestClientCert asks callers for a certificate without requiring or
	// verifying one at the handshake. Callers without one still connect; a
	// handler that needs the caller's identity verifies the presented chain
	// itself (VerifyServiceIdentity), so one listener serves both.
	RequestClientCert bool
}

type ClientTLSConfig struct {
	CACertFile        string
	CACertPEM         string
	ServerName        string
	DefaultServerName string
	AllowInsecure     bool
	// CertFile and KeyFile, when set, are this client's own internal-CA leaf,
	// presented to a server that requests one. They are re-read when the files
	// change, as a server's leaf is.
	CertFile string
	KeyFile  string
}

func ServerTLS(cfg ServerTLSConfig, logger logging.Logger) (grpc.ServerOption, error) {
	tlsConfig, err := buildServerTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	if tlsConfig == nil {
		logInsecureAllowed(logger, "gRPC server")
		return nil, nil
	}
	return ServerTLSFromConfig(tlsConfig, logger), nil
}

func ServerTLSFromConfig(tlsConfig *tls.Config, logger logging.Logger) grpc.ServerOption {
	if tlsConfig == nil {
		logInsecureAllowed(logger, "gRPC server")
		return nil
	}
	return grpc.Creds(credentials.NewTLS(tlsConfig))
}

func ClientTLS(cfg ClientTLSConfig, logger logging.Logger) (grpc.DialOption, error) {
	creds, err := ClientTransportCredentials(cfg, logger)
	if err != nil {
		return nil, err
	}
	return grpc.WithTransportCredentials(creds), nil
}

func ClientTransportCredentials(cfg ClientTLSConfig, logger logging.Logger) (credentials.TransportCredentials, error) {
	tlsConfig, reloader, insecureAllowed, err := buildClientTLS(cfg)
	if err != nil {
		return nil, err
	}
	if insecureAllowed {
		logInsecureAllowed(logger, "gRPC client")
		return insecure.NewCredentials(), nil
	}
	if reloader != nil {
		return newRotatingClientCredentials(tlsConfig, reloader), nil
	}
	return credentials.NewTLS(tlsConfig), nil
}

// HTTPServerTLSConfig returns the internal-CA server configuration for an HTTPS
// listener. The certificate is reloaded when Privateer replaces the leaf files,
// as for gRPC listeners. It returns nil when AllowInsecure permits plaintext.
func HTTPServerTLSConfig(cfg ServerTLSConfig) (*tls.Config, error) {
	return buildServerTLSConfig(cfg)
}

// HTTPClientTLSConfig returns the client configuration for an HTTPS call to an
// internal service, with the same CA and ServerName rules as ClientTLS. It
// returns nil when AllowInsecure permits plaintext.
func HTTPClientTLSConfig(cfg ClientTLSConfig) (*tls.Config, error) {
	tlsConfig, insecureAllowed, err := buildClientTLSConfig(cfg)
	if err != nil || insecureAllowed {
		return nil, err
	}
	return tlsConfig, nil
}

func buildServerTLSConfig(cfg ServerTLSConfig) (*tls.Config, error) {
	if cfg.AllowInsecure && config.IsProduction() {
		return nil, fmt.Errorf("server TLS cannot use AllowInsecure in production")
	}

	hasCert := cfg.CertFile != ""
	hasKey := cfg.KeyFile != ""
	if hasCert != hasKey {
		return nil, fmt.Errorf("both CertFile and KeyFile are required together")
	}
	if !hasCert {
		if cfg.AllowInsecure {
			return nil, nil
		}
		return nil, fmt.Errorf("server TLS requires CertFile/KeyFile or AllowInsecure=true")
	}

	reloader := &serverCertificateReloader{
		certFile: cfg.CertFile,
		keyFile:  cfg.KeyFile,
	}
	if _, err := reloader.current(); err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: reloader.getCertificate,
	}
	if cfg.RequestClientCert {
		tlsConfig.ClientAuth = tls.RequestClientCert
	}
	return tlsConfig, nil
}

type serverCertificateReloader struct {
	certFile string
	keyFile  string

	mu       sync.RWMutex
	cert     *tls.Certificate
	certStat fileStamp
	keyStat  fileStamp
}

type fileStamp struct {
	modTime time.Time
	size    int64
}

func (r *serverCertificateReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.current()
}

// getClientCertificate presents the current leaf. A leaf that cannot be read
// does not fail the dial: the caller is then anonymous, which a server that
// only requests certificates still serves.
func (r *serverCertificateReloader) getClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	if cert, err := r.current(); err == nil {
		return cert, nil
	}
	return &tls.Certificate{}, nil
}

func (r *serverCertificateReloader) current() (*tls.Certificate, error) {
	certStat, keyStat, err := statServerTLSFiles(r.certFile, r.keyFile)
	if err != nil {
		return nil, err
	}

	r.mu.RLock()
	if r.cert != nil && r.certStat == certStat && r.keyStat == keyStat {
		cert := r.cert
		r.mu.RUnlock()
		return cert, nil
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	certStat, keyStat, err = statServerTLSFiles(r.certFile, r.keyFile)
	if err != nil {
		return nil, err
	}
	if r.cert != nil && r.certStat == certStat && r.keyStat == keyStat {
		return r.cert, nil
	}

	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			return r.cert, nil
		}
		return nil, fmt.Errorf("load server tls key pair: %w", err)
	}
	// A rewrite that keeps the leaf returns the same *tls.Certificate, which
	// is how a connection tells a renewed leaf from a touched file.
	if r.cert != nil && sameCertificateChain(r.cert.Certificate, cert.Certificate) {
		r.certStat = certStat
		r.keyStat = keyStat
		return r.cert, nil
	}
	r.cert = &cert
	r.certStat = certStat
	r.keyStat = keyStat
	return r.cert, nil
}

func statServerTLSFiles(certFile, keyFile string) (fileStamp, fileStamp, error) {
	certInfo, err := os.Stat(certFile)
	if err != nil {
		return fileStamp{}, fileStamp{}, fmt.Errorf("stat server TLS cert %q: %w", certFile, err)
	}
	keyInfo, err := os.Stat(keyFile)
	if err != nil {
		return fileStamp{}, fileStamp{}, fmt.Errorf("stat server TLS key %q: %w", keyFile, err)
	}
	return fileStamp{modTime: certInfo.ModTime(), size: certInfo.Size()},
		fileStamp{modTime: keyInfo.ModTime(), size: keyInfo.Size()},
		nil
}

func buildClientTLSConfig(cfg ClientTLSConfig) (*tls.Config, bool, error) {
	tlsConfig, _, insecureAllowed, err := buildClientTLS(cfg)
	return tlsConfig, insecureAllowed, err
}

// buildClientTLS also returns the reloader of the client leaf, when one is
// configured, so gRPC credentials can retire connections that presented a
// replaced leaf.
func buildClientTLS(cfg ClientTLSConfig) (*tls.Config, *serverCertificateReloader, bool, error) {
	cfg.CACertFile = strings.TrimSpace(cfg.CACertFile)
	cfg.CACertPEM = strings.TrimSpace(cfg.CACertPEM)
	cfg.ServerName = strings.TrimSpace(cfg.ServerName)
	cfg.DefaultServerName = strings.TrimSpace(cfg.DefaultServerName)
	cfg.CertFile = strings.TrimSpace(cfg.CertFile)
	cfg.KeyFile = strings.TrimSpace(cfg.KeyFile)
	if cfg.AllowInsecure && config.IsProduction() {
		return nil, nil, false, fmt.Errorf("client TLS cannot use AllowInsecure in production")
	}
	if (cfg.CertFile == "") != (cfg.KeyFile == "") {
		return nil, nil, false, fmt.Errorf("client TLS CertFile and KeyFile are required together")
	}

	if cfg.AllowInsecure && cfg.CACertFile == "" && cfg.CACertPEM == "" && cfg.ServerName == "" {
		return nil, nil, true, nil
	}

	var (
		rootCAs *x509.CertPool
		err     error
	)
	if cfg.CACertFile != "" || cfg.CACertPEM != "" {
		rootCAs, err = x509.SystemCertPool()
		if err != nil {
			return nil, nil, false, fmt.Errorf("load system cert pool: %w", err)
		}
		if rootCAs == nil {
			rootCAs = x509.NewCertPool()
		}
	}
	if cfg.CACertFile != "" {
		pem, readErr := os.ReadFile(cfg.CACertFile)
		if readErr != nil {
			return nil, nil, false, fmt.Errorf("read CA cert %q: %w", cfg.CACertFile, readErr)
		}
		if !rootCAs.AppendCertsFromPEM(pem) {
			return nil, nil, false, fmt.Errorf("append CA cert %q: invalid PEM", cfg.CACertFile)
		}
	}
	if cfg.CACertPEM != "" {
		if !rootCAs.AppendCertsFromPEM([]byte(cfg.CACertPEM)) {
			return nil, nil, false, fmt.Errorf("append inline CA cert: invalid PEM")
		}
	}
	if rootCAs != nil && cfg.ServerName == "" {
		cfg.ServerName = cfg.DefaultServerName
	}
	if rootCAs != nil && cfg.ServerName == "" {
		return nil, nil, false, fmt.Errorf("client TLS with custom CA requires ServerName or DefaultServerName")
	}
	if rootCAs == nil {
		rootCAs, err = x509.SystemCertPool()
		if err != nil {
			return nil, nil, false, fmt.Errorf("load system cert pool: %w", err)
		}
		if rootCAs == nil {
			rootCAs = x509.NewCertPool()
		}
	}

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    rootCAs,
		ServerName: cfg.ServerName,
	}
	var reloader *serverCertificateReloader
	if cfg.CertFile != "" {
		reloader = &serverCertificateReloader{certFile: cfg.CertFile, keyFile: cfg.KeyFile}
		tlsConfig.GetClientCertificate = reloader.getClientCertificate
	}
	return tlsConfig, reloader, false, nil
}

func logInsecureAllowed(logger logging.Logger, component string) {
	if logger == nil {
		return
	}
	logger.WithField("component", component).Warn("TLS disabled via AllowInsecure")
}

func sameCertificateChain(a, b [][]byte) bool {
	return slices.EqualFunc(a, b, bytes.Equal)
}
