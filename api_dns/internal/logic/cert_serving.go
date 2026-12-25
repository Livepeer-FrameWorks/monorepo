package logic

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/api_dns/internal/store"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// What an endpoint serves for a certificate's name.
const (
	EndpointCurrent     = "current"
	EndpointReplaced    = "replaced"
	EndpointOther       = "other"
	EndpointNone        = "none"
	EndpointUnreachable = "unreachable"
)

const (
	endpointProbeTimeout     = 5 * time.Second
	endpointProbeConcurrency = 16
	topologyPageSize         = 200
)

var errNameRefused = errors.New("endpoint refuses the name")

// certificateTopology reads from Quartermaster where certificates are served.
type certificateTopology interface {
	ListClusters(ctx context.Context, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error)
	ListNodes(ctx context.Context, clusterID, nodeType, region string, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
	ListHealthyNodesForDNSForCluster(ctx context.Context, staleThresholdSeconds int, serviceType, clusterID string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error)
	ListIngressSites(ctx context.Context, clusterID, nodeID string, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListIngressSitesResponse, error)
	GetNode(ctx context.Context, nodeID string) (*quartermasterpb.NodeResponse, error)
}

// CertificateEndpoint is one TLS endpoint and the key it serves.
type CertificateEndpoint struct {
	Name            string // node ID
	Role            string // edge, foghorn or ingress
	Address         string // empty when the node has no external address
	ServerName      string
	State           string
	PublicKeySHA256 string
	Expected        bool // the endpoint is meant to serve the subject
	Detail          string
}

// ServingReport lists the endpoints that are meant to serve a certificate and
// any other that serves it. Blocker says why the certificate must not be
// revoked yet, empty when it may be.
type ServingReport struct {
	Endpoints []CertificateEndpoint
	Blocker   string
}

// Serving reports which key each endpoint serves for ref's subject.
func (a *CertificateAdmin) Serving(ctx context.Context, ref CertificateRef) (ServingReport, error) {
	found, err := a.lookup(ctx, ref)
	if err != nil {
		return ServingReport{}, err
	}
	if found.target == nil {
		return ServingReport{}, fmt.Errorf("%s %q with public key %s: %w", ref.Kind, ref.Subject, ref.PublicKeySHA256, store.ErrNotFound)
	}
	return a.serving(ctx, found)
}

func (a *CertificateAdmin) serving(ctx context.Context, found subjectCertificates) (ServingReport, error) {
	endpoints, err := a.certificateEndpoints(ctx, found)
	if err != nil {
		return ServingReport{}, fmt.Errorf("list TLS endpoints: %w", err)
	}
	a.probeAll(ctx, endpoints, found)

	report := ServingReport{}
	for _, endpoint := range endpoints {
		if endpoint.Expected || endpoint.State == EndpointCurrent || endpoint.State == EndpointReplaced {
			report.Endpoints = append(report.Endpoints, endpoint)
		}
	}
	report.Blocker = servingBlocker(report.Endpoints, found)
	return report, nil
}

func servingBlocker(endpoints []CertificateEndpoint, found subjectCertificates) string {
	if found.target.State == CertificateCurrent {
		return "it is the current certificate, replace it first"
	}
	var problems []string
	served := false
	for _, endpoint := range endpoints {
		where := fmt.Sprintf("%s (%s, %s)", endpoint.Name, endpoint.Role, endpoint.Address)
		switch {
		case endpoint.State == EndpointCurrent:
			served = true
		case endpoint.State == EndpointReplaced:
			problems = append(problems, where+" still serves it")
		case endpoint.Expected:
			problems = append(problems, where+" does not serve the replacement: "+endpoint.State)
		}
	}
	if len(problems) == 0 && found.current != nil && !served {
		problems = append(problems, "no endpoint is known to serve the replacement")
	}
	return strings.Join(problems, "; ")
}

func (a *CertificateAdmin) probeAll(ctx context.Context, endpoints []CertificateEndpoint, found subjectCertificates) {
	currentKey := ""
	if found.current != nil {
		currentKey = found.current.Ref.PublicKeySHA256
	}
	limit := make(chan struct{}, endpointProbeConcurrency)
	var wg sync.WaitGroup
	for i := range endpoints {
		if endpoints[i].Address == "" {
			endpoints[i].State, endpoints[i].Detail = EndpointUnreachable, "the node has no external address"
			continue
		}
		wg.Add(1)
		limit <- struct{}{}
		go func(endpoint *CertificateEndpoint) {
			defer func() { <-limit; wg.Done() }()
			key, err := a.probe(ctx, endpoint.Address, endpoint.ServerName)
			endpoint.PublicKeySHA256 = key
			switch {
			case errors.Is(err, errNameRefused):
				endpoint.State = EndpointNone
			case err != nil:
				endpoint.State, endpoint.Detail = EndpointUnreachable, err.Error()
			case key == currentKey:
				endpoint.State = EndpointCurrent
			case key == found.target.Ref.PublicKeySHA256:
				endpoint.State = EndpointReplaced
			default:
				endpoint.State = EndpointOther
			}
		}(&endpoints[i])
	}
	wg.Wait()
}

// certificateEndpoints returns every edge, the Foghorn instances and ingress
// hosts of the subject, each with the name to ask it for. Edges outside the
// subject's clusters are included as not expected, so one that serves the
// certificate anyway is found. Retired and evicted nodes are left out: they
// receive no certificates and no viewers.
func (a *CertificateAdmin) certificateEndpoints(ctx context.Context, found subjectCertificates) ([]CertificateEndpoint, error) {
	subject := *found.target
	if found.current != nil {
		subject = *found.current
	}
	expectedCluster, err := a.expectedClusters(ctx, subject.Ref, found.current != nil)
	if err != nil {
		return nil, err
	}
	tenantBundle := strings.HasPrefix(subject.Ref.Subject, "tenant:")

	var clusters []*quartermasterpb.InfrastructureCluster
	err = forEachTopologyPage(func(page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, listErr := a.topology.ListClusters(ctx, page)
		if listErr != nil {
			return nil, listErr
		}
		clusters = append(clusters, resp.GetClusters()...)
		return resp.GetPagination(), nil
	})
	if err != nil {
		return nil, fmt.Errorf("list clusters: %w", err)
	}

	var endpoints []CertificateEndpoint
	seen := map[string]struct{}{}
	add := func(node *quartermasterpb.InfrastructureNode, role string, port int, serverName string, expected bool) {
		if serverName == "" {
			return
		}
		endpoint := CertificateEndpoint{
			Name: node.GetNodeId(), Role: role, ServerName: serverName, Expected: expected,
		}
		if ip := strings.TrimSpace(node.GetExternalIp()); ip != "" {
			endpoint.Address = net.JoinHostPort(ip, strconv.Itoa(port))
		}
		key := endpoint.Name + " " + role + " " + endpoint.Address + " " + serverName
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		endpoints = append(endpoints, endpoint)
	}

	for _, cluster := range clusters {
		expected := expectedCluster(cluster)
		err = forEachTopologyPage(func(page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
			resp, listErr := a.topology.ListNodes(ctx, cluster.GetClusterId(), "edge", "", page)
			if listErr != nil {
				return nil, listErr
			}
			for _, node := range resp.GetNodes() {
				if !quartermasterpb.NodeStatusIsTerminal(node.GetStatus()) {
					add(node, "edge", 443, probeName(subject.Domains, "edge"), expected)
				}
			}
			return resp.GetPagination(), nil
		})
		if err != nil {
			return nil, fmt.Errorf("list edges of %s: %w", cluster.GetClusterId(), err)
		}
		if !expected || subject.Ref.Subject == BundleIDPlatformEdgeGlobal {
			continue
		}
		foghorns, listErr := a.topology.ListHealthyNodesForDNSForCluster(ctx, 0, "foghorn", cluster.GetClusterId())
		if listErr != nil {
			return nil, fmt.Errorf("list Foghorn nodes of %s: %w", cluster.GetClusterId(), listErr)
		}
		for _, node := range foghorns.GetNodes() {
			// A Foghorn host serves tenant names from its ingress, and its
			// cluster's names on the control listener edges connect to.
			if tenantBundle {
				add(node, "ingress", 443, probeName(subject.Domains, "foghorn"), true)
			} else {
				add(node, "foghorn", servicedefs.FoghornExternalGRPCPort, probeName(subject.Domains, "foghorn"), true)
			}
		}
	}

	if subject.Ref.Kind != store.HeldTLSBundle || tenantBundle {
		return endpoints, nil
	}
	var sites []*quartermasterpb.IngressSite
	err = forEachTopologyPage(func(page *commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error) {
		resp, listErr := a.topology.ListIngressSites(ctx, "", "", page)
		if listErr != nil {
			return nil, listErr
		}
		sites = append(sites, resp.GetSites()...)
		return resp.GetPagination(), nil
	})
	if err != nil {
		return nil, fmt.Errorf("list ingress sites: %w", err)
	}
	for _, site := range sites {
		if site.GetTlsBundleId() != subject.Ref.Subject {
			continue
		}
		index := slices.IndexFunc(site.GetDomains(), func(domain string) bool {
			return !strings.HasPrefix(domain, "*.") && coveredBy(subject.Domains, domain)
		})
		if index < 0 {
			continue
		}
		resp, getErr := a.topology.GetNode(ctx, site.GetNodeId())
		if getErr != nil {
			return nil, fmt.Errorf("read ingress node %s: %w", site.GetNodeId(), getErr)
		}
		if node := resp.GetNode(); node != nil && !quartermasterpb.NodeStatusIsTerminal(node.GetStatus()) {
			add(node, "ingress", 443, site.GetDomains()[index], found.current != nil)
		}
	}
	return endpoints, nil
}

// expectedClusters tells which clusters' endpoints are meant to serve the
// subject. A removed subject is expected nowhere.
func (a *CertificateAdmin) expectedClusters(ctx context.Context, ref CertificateRef, exists bool) (func(*quartermasterpb.InfrastructureCluster) bool, error) {
	none := func(*quartermasterpb.InfrastructureCluster) bool { return false }
	if !exists || ref.Kind != store.HeldTLSBundle {
		return none, nil
	}
	if tenantID, tenantBundle := strings.CutPrefix(ref.Subject, "tenant:"); tenantBundle {
		authorized, err := a.certs.store.ListTenantAliasAuthorizedClusters(ctx, tenantID)
		if err != nil {
			return nil, fmt.Errorf("list clusters of tenant alias: %w", err)
		}
		return func(cluster *quartermasterpb.InfrastructureCluster) bool {
			return cluster.GetIsActive() && slices.Contains(authorized, cluster.GetClusterId())
		}, nil
	}
	if ref.Subject == BundleIDPlatformEdgeGlobal {
		return func(cluster *quartermasterpb.InfrastructureCluster) bool {
			return cluster.GetIsActive() && cluster.GetIsPlatformOfficial()
		}, nil
	}
	if !strings.HasPrefix(ref.Subject, "cluster:") {
		return none, nil
	}
	return func(cluster *quartermasterpb.InfrastructureCluster) bool {
		return cluster.GetIsActive() && ClusterBundleID(ClusterSlug(cluster)) == ref.Subject
	}, nil
}

// probeName picks the name to ask an endpoint for: label under the
// certificate's wildcard, else its name that starts with label, else its
// first name.
func probeName(domains []string, label string) string {
	exact := ""
	for _, domain := range domains {
		if base, wildcard := strings.CutPrefix(domain, "*."); wildcard {
			return label + "." + base
		}
		if exact == "" || strings.HasPrefix(domain, label+".") {
			exact = domain
		}
	}
	return exact
}

func forEachTopologyPage(fetch func(*commonpb.CursorPaginationRequest) (*commonpb.CursorPaginationResponse, error)) error {
	request := &commonpb.CursorPaginationRequest{First: topologyPageSize}
	for {
		page, err := fetch(request)
		if err != nil {
			return err
		}
		if !page.GetHasNextPage() {
			return nil
		}
		end := page.GetEndCursor()
		if end == "" || end == request.GetAfter() {
			return fmt.Errorf("inconsistent pagination: cursor %q did not advance", end)
		}
		request = &commonpb.CursorPaginationRequest{First: topologyPageSize, After: &end}
	}
}

// probeServedKey returns the public key of the leaf an endpoint presents for
// serverName. It verifies no trust, because the question is which certificate
// is served, and sends nothing after the handshake.
func probeServedKey(ctx context.Context, address, serverName string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	dialer := &tls.Dialer{Config: &tls.Config{
		ServerName:         serverName,
		NextProtos:         []string{"h2", "http/1.1"},
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // reads which certificate is served, trusts nothing
	}}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		var alert *net.OpError
		if errors.As(err, &alert) && alert.Op == "remote error" {
			return "", fmt.Errorf("%w: %w", errNameRefused, err)
		}
		return "", err
	}
	defer func() { _ = conn.Close() }()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok || len(tlsConn.ConnectionState().PeerCertificates) == 0 {
		return "", errors.New("endpoint presented no certificate")
	}
	return leafKeySHA256(tlsConn.ConnectionState().PeerCertificates[0]), nil
}
