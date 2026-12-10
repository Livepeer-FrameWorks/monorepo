package cmd

import (
	"context"
	"os"
	"slices"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

// TestMain renders Kafka at the open stage, read from no host, wherever a
// test does not set the authentication stage itself; kafka_auth_test.go
// covers the stages and restores the production seams it exercises.
func TestMain(m *testing.M) {
	kafkaAuthUnresolvedStage = kafkaAuthOpen
	observeKafkaAuthStagesFn = func(_ context.Context, _ *ssh.Pool, _ *inventory.Manifest, cluster *kafkaClusterView) ([]string, error) {
		return slices.Repeat([]string{kafkaAuthOpen}, len(cluster.Controllers)+len(cluster.Brokers)), nil
	}
	os.Exit(m.Run())
}
