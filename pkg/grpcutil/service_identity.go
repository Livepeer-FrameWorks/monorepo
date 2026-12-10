package grpcutil

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// Internal-CA leaves name the node and service they were issued to in one URI
// SAN of this shape. The issuer (Navigator, or the CLI's bootstrap pair) binds
// the node from Quartermaster's cert-sync token and the service from the node's
// registered service instances, so the URI is as trustworthy as the CA.
const (
	serviceIdentityScheme      = "spiffe"
	serviceIdentityTrustDomain = "frameworks.internal"
)

// ServiceIdentity is the node and service an internal-CA leaf was issued to.
type ServiceIdentity struct {
	NodeID      string
	ServiceType string
}

// ErrNoServiceIdentity reports a caller that presented no certificate, or a
// certificate that names no service identity (a leaf issued before identities
// were added). It is distinct from a presented identity that fails
// verification, which is a refusal.
var ErrNoServiceIdentity = errors.New("caller presented no service identity")

// ServiceIdentityURI is the URI SAN an internal leaf for serviceType on nodeID
// carries.
func ServiceIdentityURI(nodeID, serviceType string) (*url.URL, error) {
	nodeID = strings.TrimSpace(nodeID)
	serviceType = strings.TrimSpace(serviceType)
	if !validIdentitySegment(nodeID) || !validIdentitySegment(serviceType) {
		return nil, fmt.Errorf("service identity needs a node id and service type without '/': %q, %q", nodeID, serviceType)
	}
	return &url.URL{
		Scheme: serviceIdentityScheme,
		Host:   serviceIdentityTrustDomain,
		Path:   "/node/" + nodeID + "/service/" + serviceType,
	}, nil
}

func validIdentitySegment(value string) bool {
	return value != "" && !strings.ContainsAny(value, "/?#") && strings.TrimSpace(value) == value
}

// ParseServiceIdentity reads the identity URI SAN off a leaf without verifying
// it. A leaf with no identity URI returns ErrNoServiceIdentity; one with more
// than one is malformed.
func ParseServiceIdentity(leaf *x509.Certificate) (ServiceIdentity, error) {
	if leaf == nil {
		return ServiceIdentity{}, ErrNoServiceIdentity
	}
	var found []ServiceIdentity
	for _, uri := range leaf.URIs {
		if uri == nil || uri.Scheme != serviceIdentityScheme || uri.Host != serviceIdentityTrustDomain {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(uri.Path, "/"), "/")
		if len(parts) != 4 || parts[0] != "node" || parts[2] != "service" ||
			!validIdentitySegment(parts[1]) || !validIdentitySegment(parts[3]) {
			return ServiceIdentity{}, fmt.Errorf("malformed service identity %q", uri.String())
		}
		found = append(found, ServiceIdentity{NodeID: parts[1], ServiceType: parts[3]})
	}
	switch len(found) {
	case 0:
		return ServiceIdentity{}, ErrNoServiceIdentity
	case 1:
		return found[0], nil
	default:
		return ServiceIdentity{}, errors.New("certificate names more than one service identity")
	}
}

// VerifyServiceIdentity verifies a caller's presented chain against roots and
// returns the identity its leaf names. roots must hold only the internal CA:
// the Web PKI would accept any public certificate, and Foghorn's own ACME
// wildcard covers names that look internal. A chain without an identity URI is
// ErrNoServiceIdentity, checked before the chain so a leaf issued before
// identities (server-auth only) reads as anonymous rather than forged.
func VerifyServiceIdentity(chain []*x509.Certificate, roots *x509.CertPool, now time.Time) (ServiceIdentity, error) {
	if len(chain) == 0 || chain[0] == nil {
		return ServiceIdentity{}, ErrNoServiceIdentity
	}
	identity, err := ParseServiceIdentity(chain[0])
	if err != nil {
		return ServiceIdentity{}, err
	}
	if roots == nil {
		return ServiceIdentity{}, errors.New("no internal CA to verify the service identity against")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range chain[1:] {
		if cert != nil {
			intermediates.AddCert(cert)
		}
	}
	if _, err := chain[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return ServiceIdentity{}, fmt.Errorf("verify service identity %s/%s: %w", identity.NodeID, identity.ServiceType, err)
	}
	return identity, nil
}

// PeerCertificates returns the chain the caller of a gRPC request presented
// over TLS, or nil when it presented none or the transport is not TLS.
func PeerCertificates(ctx context.Context) []*x509.Certificate {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil || p.AuthInfo == nil {
		return nil
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return nil
	}
	return info.State.PeerCertificates
}

// LoadInternalCAPool reads the internal CA bundle into a pool that holds only
// it, never the system roots.
func LoadInternalCAPool(caFile string) (*x509.CertPool, error) {
	caFile = strings.TrimSpace(caFile)
	if caFile == "" {
		return nil, errors.New("internal CA path is empty")
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read internal CA %q: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("internal CA %q holds no certificate", caFile)
	}
	return pool, nil
}
