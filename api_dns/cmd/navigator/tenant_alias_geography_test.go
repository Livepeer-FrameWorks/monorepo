package main

import (
	"context"
	"testing"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type aliasGeographyReader struct {
	nodes     []*quartermasterpb.InfrastructureNode
	unhealthy []*quartermasterpb.InfrastructureNode
	total     int32
}

func (r aliasGeographyReader) GetNode(context.Context, string) (*quartermasterpb.NodeResponse, error) {
	return nil, nil
}
func (r aliasGeographyReader) GetCluster(context.Context, string) (*quartermasterpb.ClusterResponse, error) {
	return nil, nil
}
func (r aliasGeographyReader) ListHealthyNodesForDNSForCluster(context.Context, int, string, string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	return &quartermasterpb.ListHealthyNodesForDNSResponse{Nodes: r.nodes, UnhealthyNodes: r.unhealthy, TotalNodes: r.total}, nil
}
func TestTenantAliasAddressAdapterPreservesGeography(t *testing.T) {
	lat, lon := 39.0, -77.0
	ip := "192.0.2.10"
	reader := aliasGeographyReader{nodes: []*quartermasterpb.InfrastructureNode{{NodeId: "us", ExternalIp: &ip, Latitude: &lat, Longitude: &lon}}}
	got, err := (quartermasterEdgeResolver{qm: reader}).ResolveServiceAddressesForClusters(t.Context(), "foghorn", []string{"media-us-1"}, 90)
	if err != nil || len(got) != 1 {
		t.Fatalf("addresses: %v, %v", got, err)
	}
	if got[0].Latitude == nil || got[0].Longitude == nil || *got[0].Latitude != lat || *got[0].Longitude != lon {
		t.Fatalf("alias adapter lost node coordinates: %+v", got[0])
	}
}

func TestTenantAliasAddressAdapterNamesUnhealthyNodes(t *testing.T) {
	ip := "192.0.2.10"
	reader := aliasGeographyReader{total: 1, unhealthy: []*quartermasterpb.InfrastructureNode{{NodeId: "us", ExternalIp: &ip}}}
	got, err := (quartermasterEdgeResolver{qm: reader}).ResolveServiceAddressesForClusters(t.Context(), "edge", []string{"media-us-1"}, 90)
	if err != nil || len(got) != 1 || !got[0].Unhealthy || got[0].IP != ip {
		t.Fatalf("addresses: %+v, %v", got, err)
	}
	// Counted but not named: the caller must not read this as removed nodes.
	if got, err = (quartermasterEdgeResolver{qm: aliasGeographyReader{total: 1}}).ResolveServiceAddressesForClusters(t.Context(), "edge", []string{"media-us-1"}, 90); err == nil {
		t.Fatalf("unnamed unhealthy node read as removed: %+v", got)
	}
}
