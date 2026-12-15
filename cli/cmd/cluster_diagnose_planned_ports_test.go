package cmd

import (
	"testing"

	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// A reverse proxy serves the public HTTP and HTTPS ports, a ClickHouse node
// its Prometheus endpoint and a MirrorMaker2 worker its REST server: diagnose
// ports and the host-inventory listener rule both plan them.
func TestDiagnosePlannedPortsCoverProxyClickHouseMetricsAndMirrorMakerREST(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{"central": {Name: "central"}, "regional": {Name: "regional"}, "ch": {Name: "ch"}, "cdn": {Name: "cdn"}},
		Infrastructure: inventory.InfrastructureConfig{
			ClickHouse: &inventory.ClickHouseConfig{Enabled: true, Nodes: []inventory.ClickHouseNode{{Host: "ch", ID: 1}}},
			Kafka: &inventory.KafkaConfig{
				Enabled: true, ClusterID: "eu", RegionID: "eu-west",
				Brokers: []inventory.KafkaBroker{{Host: "regional", ID: 1}},
				MirrorMaker: &inventory.KafkaMirrorMakerConfig{Enabled: true, Links: []inventory.KafkaMirrorLink{
					{Source: "us-east", Target: "eu-west", Hosts: []string{"regional"}},
				}},
			},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Hosts: []string{"central", "regional"}},
			"caddy": {Enabled: true, Host: "cdn"},
		},
	}
	planned := diagnosePlannedPorts(manifest, nil)
	for host, ports := range map[string][]int{
		"central":  {servicedefs.PublicHTTPPort, servicedefs.PublicHTTPSPort},
		"cdn":      {servicedefs.PublicHTTPPort, servicedefs.PublicHTTPSPort},
		"regional": {servicedefs.PublicHTTPPort, servicedefs.PublicHTTPSPort, servicedefs.KafkaMirrorMakerRESTPort},
		"ch":       {servicedefs.ClickHousePrometheusPort},
	} {
		for _, port := range ports {
			if planned[host][port] == "" {
				t.Errorf("%s:%d not planned: %v", host, port, planned[host])
			}
		}
	}
}
