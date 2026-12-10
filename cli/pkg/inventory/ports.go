package inventory

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

type portRegistry map[string]map[int]string

func (m *Manifest) validatePortCollisions() error {
	registry := portRegistry{}

	addPort := func(host string, port int, owner string) error {
		if host == "" || port == 0 {
			return nil
		}
		if registry[host] == nil {
			registry[host] = map[int]string{}
		}
		if existing, ok := registry[host][port]; ok && existing != owner {
			return fmt.Errorf("port %d on host '%s' is used by %s and %s", port, host, existing, owner)
		}
		registry[host][port] = owner
		return nil
	}

	if err := m.registerInfrastructurePorts(addPort); err != nil {
		return err
	}
	if err := m.registerServicePorts(addPort, m.Services, "service"); err != nil {
		return err
	}
	if err := m.registerServicePorts(addPort, m.Interfaces, "interface"); err != nil {
		return err
	}
	if err := m.registerServicePorts(addPort, m.Observability, "observability"); err != nil {
		return err
	}

	return nil
}

// InfrastructurePortOwners returns, per host name, every port the manifest's
// SQL deployments, ClickHouse and Kafka bind there, keyed to its owner. It is
// the same registry validation checks for collisions; a port two owners
// claim keeps its first owner.
func (m *Manifest) InfrastructurePortOwners() map[string]map[int]string {
	owners := map[string]map[int]string{}
	//nolint:errcheck // this addPort never fails.
	_ = m.registerInfrastructurePorts(func(host string, port int, owner string) error {
		if host == "" || port == 0 {
			return nil
		}
		if owners[host] == nil {
			owners[host] = map[int]string{}
		}
		if _, ok := owners[host][port]; !ok {
			owners[host][port] = owner
		}
		return nil
	})
	return owners
}

func (m *Manifest) registerInfrastructurePorts(addPort func(string, int, string) error) error {
	for _, deployment := range m.SQLDeployments() {
		pg := deployment.Config
		port := pg.EffectivePort()
		if err := addPort(pg.Host, port, "postgres"); err != nil {
			return err
		}
		for _, node := range pg.Nodes {
			owner := fmt.Sprintf("postgres-node-%d", node.ID)
			if err := addPort(node.Host, port, owner); err != nil {
				return err
			}
		}
		for _, inst := range pg.Instances {
			instPort := inst.Port
			if instPort == 0 {
				instPort = servicedefs.PostgresPort
			}
			if err := addPort(inst.Host, instPort, "postgres-"+inst.Name); err != nil {
				return err
			}
		}
		if pg.IsYugabyte() {
			for _, node := range pg.Nodes {
				owner := fmt.Sprintf("yugabyte-node-%d", node.ID)
				masterRPCPort := node.RpcPort
				if masterRPCPort == 0 {
					masterRPCPort = servicedefs.YugabyteMasterRPCPort
				}
				for _, listener := range []struct {
					port int
					name string
				}{
					{masterRPCPort, "-master-rpc"},
					{servicedefs.YugabyteMasterWebPort, "-master-web"},
					{servicedefs.YugabyteTServerRPCPort, "-tserver-rpc"},
					{servicedefs.YugabyteTServerWebPort, "-tserver-web"},
					// Closing listeners: a tserver started before the role
					// turned YCQL off still holds them.
					{servicedefs.YugabyteYCQLPort, "-ycql"},
					{servicedefs.YugabyteYCQLWebPort, "-ycql-web"},
					{servicedefs.YugabyteYSQLWebPort, "-ysql-web"},
				} {
					if err := addPort(node.Host, listener.port, owner+listener.name); err != nil {
						return err
					}
				}
			}
		}
	}

	if ch := m.Infrastructure.ClickHouse; ch != nil && ch.Enabled {
		// A Replicated cluster always runs a colocated standalone Keeper, so its
		// client/raft ports are accounted for too — otherwise a manifest could
		// pass validation while another service collides with Keeper.
		clustered := len(ch.Nodes) > 0
		for _, chHost := range ch.AllHosts() {
			for _, ps := range servicedefs.ClickHousePorts(ch.Port, clustered) {
				if err := addPort(chHost, ps.Port, ps.Name); err != nil {
					return err
				}
			}
			// A server started before the role turned these off still holds them.
			for _, closing := range servicedefs.ClosingListeners {
				if closing.Component != "clickhouse" {
					continue
				}
				if err := addPort(chHost, closing.Port, "clickhouse-"+closing.Name); err != nil {
					return err
				}
			}
		}
	}

	if m.Infrastructure.Kafka != nil && m.Infrastructure.Kafka.Enabled {
		for _, broker := range m.Infrastructure.Kafka.Brokers {
			port := broker.Port
			if port == 0 {
				if defaultPort, ok := servicedefs.DefaultPort("kafka"); ok {
					port = defaultPort
				}
			}
			owner := fmt.Sprintf("kafka-broker-%d", broker.ID)
			if err := addPort(broker.Host, port, owner); err != nil {
				return err
			}
		}

		// Dedicated controllers
		for _, ctrl := range m.Infrastructure.Kafka.Controllers {
			port := ctrl.Port
			if port == 0 {
				port = servicedefs.KafkaControllerPort
			}
			owner := fmt.Sprintf("kafka-controller-%d", ctrl.ID)
			if err := addPort(ctrl.Host, port, owner); err != nil {
				return err
			}
		}

		// Combined mode: each broker also listens on the controller port
		if len(m.Infrastructure.Kafka.Controllers) == 0 {
			ctrlPort := m.Infrastructure.Kafka.ControllerPort
			if ctrlPort == 0 {
				ctrlPort = servicedefs.KafkaControllerPort
			}
			for _, broker := range m.Infrastructure.Kafka.Brokers {
				owner := fmt.Sprintf("kafka-broker-%d-controller", broker.ID)
				if err := addPort(broker.Host, ctrlPort, owner); err != nil {
					return err
				}
			}
		}

		// A host may carry several links; it runs one MirrorMaker2 worker
		// with one REST server for all of them.
		if mm := m.Infrastructure.Kafka.MirrorMaker; mm != nil && mm.Enabled {
			workers := map[string]bool{}
			for _, link := range mm.Links {
				for _, host := range link.Hosts {
					host = strings.TrimSpace(host)
					if host == "" || workers[host] {
						continue
					}
					workers[host] = true
					if err := addPort(host, servicedefs.KafkaMirrorMakerRESTPort, "kafka-mirrormaker"); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (m *Manifest) registerServicePorts(addPort func(string, int, string) error, services map[string]ServiceConfig, label string) error {
	ids := make([]string, 0, len(services))
	for id := range services {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		cfg := services[id]
		if !cfg.Enabled {
			continue
		}
		hosts := resolveServiceHosts(cfg)
		if len(hosts) == 0 {
			continue
		}
		port := cfg.Port
		if port == 0 {
			if defaultPort, ok := servicedefs.DefaultPort(id); ok {
				port = defaultPort
			}
		}
		grpcPort := cfg.GRPCPort
		if grpcPort == 0 {
			if defaultPort, ok := servicedefs.DefaultGRPCPort(id); ok {
				grpcPort = defaultPort
			}
		}
		for _, host := range hosts {
			if err := addPort(host, port, fmt.Sprintf("%s:%s", label, id)); err != nil {
				return err
			}
			if grpcPort != 0 && grpcPort != port {
				if err := addPort(host, grpcPort, fmt.Sprintf("%s:%s-grpc", label, id)); err != nil {
					return err
				}
			}
			for _, auxiliary := range servicedefs.AuxiliaryPorts(id) {
				if err := addPort(host, auxiliary.Port, auxiliary.Name); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func resolveServiceHosts(cfg ServiceConfig) []string {
	if cfg.Host != "" {
		return []string{cfg.Host}
	}
	return cfg.Hosts
}
