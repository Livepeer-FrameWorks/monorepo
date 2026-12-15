package servicedefs

import "strings"

// Ports of the listeners the platform runs beside its services' primary and
// gRPC ports: third-party data and observability components, their exporters,
// and the auxiliary listeners of FrameWorks services. The CLI's provisioning,
// scrape targets, port-collision accounting, diagnose and doctor read these
// instead of repeating the numbers.
const (
	PostgresPort = 5432

	YugabyteMasterRPCPort  = 7100
	YugabyteMasterWebPort  = 7000
	YugabyteTServerRPCPort = 9100
	YugabyteTServerWebPort = 11000
	YugabyteYSQLPort       = 5433
	YugabyteYCQLPort       = 9042
	// YugabyteYCQLWebPort and YugabyteYSQLWebPort are the tserver's
	// compiled-in CQL proxy and YSQL metrics webservers.
	YugabyteYCQLWebPort = 12000
	YugabyteYSQLWebPort = 13000

	KafkaBrokerPort          = 9092
	KafkaControllerPort      = 9093
	KafkaBrokerJMXPort       = 9405
	KafkaControllerJMXPort   = 9406
	KafkaMirrorMakerRESTPort = 8083
	KafkaMirrorMakerJMXPort  = 9404
	// KafkaSASLPortOffset is the distance from a Kafka PLAINTEXT listener's
	// port (the port a manifest names) to its SASL counterpart's, which the
	// kafka role binds from the listen authentication stage on and alone once
	// enforced (roles/kafka/defaults/main.yml).
	KafkaSASLPortOffset = 2

	ClickHousePrometheusPort = 9363
	// ClickHouseMySQLPort and ClickHousePostgreSQLPort are the wire-protocol
	// compatibility listeners the idealista config.xml renders; the
	// clickhouse role removes them (see ClosingListeners).
	ClickHouseMySQLPort      = 9004
	ClickHousePostgreSQLPort = 9005

	RedisPort         = 6379
	RedisSentinelPort = 26379

	// ExporterPortOffset places a Postgres or Redis exporter at its database
	// port plus this offset.
	ExporterPortOffset = 10000

	NodeExporterPort = 9110

	// DecklogMetricsPort is Decklog's HTTP listener for health, readiness and
	// metrics; its API is gRPC on its primary port.
	DecklogMetricsPort = 18026
	// NetworkObserverInternalPort is network-observer's internal-CA HTTPS
	// copy of its API.
	NetworkObserverInternalPort = 18034

	LivepeerGatewayCLIPort = 7935
	// LivepeerGatewayRTMPPort keeps go-livepeer's RTMP listener, which an empty
	// address would put on Mist's 1935, on its own loopback port.
	LivepeerGatewayRTMPPort = 1936
	LivepeerSignerCLIPort   = 3935

	// PublicHTTPPort and PublicHTTPSPort are the public listeners of a
	// cluster host's reverse proxy (nginx or Caddy) and of an edge's Caddy.
	PublicHTTPPort  = 80
	PublicHTTPSPort = 443

	// CaddyAdminPort is the loopback admin API of a cluster node's Caddy. A
	// native Linux edge's Caddy serves only its metrics there and its admin
	// API on a unix socket.
	CaddyAdminPort = 2019

	// MetabaseContainerPort is where the Metabase image listens inside its
	// container; the host publishes it on Metabase's DefaultPort.
	MetabaseContainerPort = 3000
	ChatwootContainerPort = 3000
	ListmonkContainerPort = 9000

	// PrivateerDNSPort is Privateer's loopback resolver for .internal names.
	PrivateerDNSPort = 53
)

// ClosingListener is a listener the platform's configuration turns off without
// restarting the process that holds it: the process keeps the socket until it
// next starts for its own reasons. Placement keeps the port reserved meanwhile.
type ClosingListener struct {
	Port      int
	Component string
	// Name labels the port in placement, as <component>-<Name>.
	Name string
}

// ClosingListeners are the closing listeners of the data services. Nothing
// connects to them; the roles render them off and do not restart for it.
var ClosingListeners = []ClosingListener{
	{ClickHouseMySQLPort, "clickhouse", "mysql"},
	{ClickHousePostgreSQLPort, "clickhouse", "postgresql"},
	{YugabyteYCQLPort, "yugabyte", "ycql"},
	{YugabyteYCQLWebPort, "yugabyte", "ycql-web"},
}

// ClosingListenerAt returns the closing listener on port, if any.
func ClosingListenerAt(port int) (ClosingListener, bool) {
	for _, listener := range ClosingListeners {
		if listener.Port == port {
			return listener, true
		}
	}
	return ClosingListener{}, false
}

// namedListenerPorts are the listeners ListenerPort names that are neither a
// service's primary, gRPC nor auxiliary port.
var namedListenerPorts = map[string]int{
	"mistserver.rtmp":    MistRTMPPort,
	"mistserver.srt":     MistSRTPort,
	"chatwoot.container": ChatwootContainerPort,
}

// ListenerPort returns the port of a registered listener named <service> (its
// primary port), <service>.grpc (its gRPC port), <service>.<name> for its
// auxiliary listener <service>-<name>, or one of namedListenerPorts.
// Configuration defaults name ports this way (pkg/config @port tokens).
func ListenerPort(key string) (int, bool) {
	if port, ok := namedListenerPorts[key]; ok {
		return port, true
	}
	service, listener, sub := strings.Cut(key, ".")
	if !sub {
		port, ok := DefaultPort(service)
		return port, ok && port > 0
	}
	if listener == "grpc" {
		return DefaultGRPCPort(service)
	}
	for _, aux := range auxiliaryPorts[service] {
		if aux.Name == service+"-"+listener {
			return aux.Port, true
		}
	}
	return 0, false
}

// KafkaSASLPort returns the SASL listener port of the Kafka broker or
// controller whose PLAINTEXT listener is plaintextPort.
func KafkaSASLPort(plaintextPort int) int {
	return plaintextPort + KafkaSASLPortOffset
}

// ExporterPort returns the exporter port of a Postgres or Redis instance
// listening on dbPort.
func ExporterPort(dbPort int) int {
	return dbPort + ExporterPortOffset
}

// ContainerPorts are the in-container listeners of third-party images whose
// host port (DefaultPort) differs from the port the image binds.
var ContainerPorts = map[string]int{
	"metabase": MetabaseContainerPort,
	"chatwoot": ChatwootContainerPort,
	"listmonk": ListmonkContainerPort,
}

// InfrastructurePorts are the default ports of components the CLI provisions
// that are not FrameWorks services in Services.
var InfrastructurePorts = map[string]int{
	"kafka-controller":  KafkaControllerPort,
	"kafka-mirrormaker": KafkaMirrorMakerRESTPort,
	"redis":             RedisPort,
	"yugabyte":          YugabyteYSQLPort,
}

// RegisteredPorts returns every port number this package owns: service
// primary, gRPC and auxiliary ports, Mist's, WireGuard's and the constants
// above. Callers that must not repeat a registered number check against it.
func RegisteredPorts() map[int]bool {
	ports := map[int]bool{}
	for _, svc := range Services {
		if svc.DefaultPort > 0 {
			ports[svc.DefaultPort] = true
		}
	}
	for _, svc := range grpcServices {
		ports[svc.Port] = true
	}
	for _, aux := range auxiliaryPorts {
		for _, spec := range aux {
			ports[spec.Port] = true
		}
	}
	for _, spec := range ClickHousePorts(0, true) {
		ports[spec.Port] = true
	}
	for _, port := range InfrastructurePorts {
		ports[port] = true
	}
	for _, port := range []int{
		FoghornInternalGRPCPort, MistAPIPort, MistRTMPPort, MistDTSCPort, MistRTSPPort, MistSRTPort, MistWebRTCPort,
		WireGuardPort, PostgresPort, YugabyteMasterRPCPort, YugabyteMasterWebPort, YugabyteTServerRPCPort,
		YugabyteTServerWebPort, YugabyteYSQLPort, YugabyteYCQLPort, YugabyteYCQLWebPort, YugabyteYSQLWebPort,
		KafkaBrokerPort, KafkaControllerPort, KafkaBrokerJMXPort, KafkaControllerJMXPort, KafkaMirrorMakerRESTPort,
		KafkaMirrorMakerJMXPort, ClickHousePrometheusPort, ClickHouseMySQLPort, ClickHousePostgreSQLPort, RedisPort, RedisSentinelPort, ExporterPort(PostgresPort),
		ExporterPort(RedisPort), NodeExporterPort, DecklogMetricsPort, NetworkObserverInternalPort,
		LivepeerGatewayCLIPort, LivepeerGatewayRTMPPort, LivepeerSignerCLIPort, CaddyAdminPort,
	} {
		ports[port] = true
	}
	return ports
}
