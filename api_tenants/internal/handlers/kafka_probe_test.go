package handlers

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
)

func kafkaInstance(t *testing.T, addr string) serviceInstance {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return serviceInstance{id: "inst-kafka-eu-west-2", serviceID: "kafka-eu-west-2", proto: "kafka", host: host, port: n}
}

// A broker registered on its SASL listener is checked with an ApiVersions
// exchange it answers before authentication: healthy without credentials.
func TestKafkaHealthProbeAnswersOnASASLListenerWithoutCredentials(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.EnableSASL(), kfake.Superuser("SCRAM-SHA-512", "kafka-broker", "secret"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	inst := kafkaInstance(t, cluster.ListenAddrs()[0])
	proto, skip := healthProbeProtocol(inst)
	if skip != "" {
		t.Fatalf("kafka instance skipped: %s", skip)
	}
	if err := (healthProbe{}).check(inst, proto); err != nil {
		t.Fatalf("kafka probe of a live SASL broker failed: %v", err)
	}
}

// A listener that accepts connections but does not answer Kafka requests is
// not a healthy broker, and a closed port is not either.
func TestKafkaHealthProbeFailsWithoutAKafkaAnswer(t *testing.T) {
	lc := net.ListenConfig{}
	listener, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			_ = conn.Close()
		}
	}()
	if probeErr := (healthProbe{}).check(kafkaInstance(t, listener.Addr().String()), "kafka"); probeErr == nil {
		t.Fatal("kafka probe passed against a listener that answers no Kafka request")
	}

	closed, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := closed.Addr().String()
	_ = closed.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if probeErr := checkKafkaAPIVersions(ctx, addr); probeErr == nil {
		t.Fatal("kafka probe passed against a closed port")
	}
}
