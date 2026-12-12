package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func TestInfraAuthSelectsInfrastructureAndPreservesMissingEvidence(t *testing.T) {
	manifest := &inventory.Manifest{Type: "cluster", Hosts: map[string]inventory.Host{
		"central": {}, "edge": {},
	}, Infrastructure: inventory.InfrastructureConfig{
		Kafka:      &inventory.KafkaConfig{Enabled: true, Brokers: []inventory.KafkaBroker{{Host: "central"}}},
		ClickHouse: &inventory.ClickHouseConfig{Enabled: true, Nodes: []inventory.ClickHouseNode{{Host: "central"}}},
	}}
	var commands []string
	runner := replyRunnerFor(func(host, command string) (string, int) {
		if host != "central" {
			t.Errorf("probed non-infrastructure host %s", host)
		}
		switch {
		case strings.Contains(command, "frameworks-kafka.service"):
			return "4 10000", 0
		case strings.Contains(command, "clickhouse-server.service"):
			return "0 12", 0
		default:
			return "unused raw fixture data should stay on the host", 1
		}
	}, &commands)
	var out strings.Builder
	if err := diagnoseInfraAuth(t.Context(), &out, manifest, runner, "24 hours ago", true); err != nil {
		t.Fatal(err)
	}
	var report infraAuthReport
	if err := json.Unmarshal([]byte(out.String()), &report); err != nil || len(report.Observations) != 3 || len(commands) != 3 ||
		report.UnauthenticatedSuccesses != nil || strings.Contains(out.String(), "raw fixture") {
		t.Fatalf("diagnosis: %s (%v)", out.String(), err)
	}
	clickhouse, kafka, keeper := report.Observations[0], report.Observations[1], report.Observations[2]
	if clickhouse.Service != "clickhouse" || clickhouse.Refusals == nil || *clickhouse.Refusals != 0 ||
		kafka.Service != "kafka" || kafka.Refusals == nil || *kafka.Refusals != 4 || !kafka.Truncated || keeper.Refusals != nil {
		t.Fatalf("incorrect journal observations: %+v", report.Observations)
	}
}
