package provisioner

import (
	"context"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
)

// The role defaults to the open stage, so a task rendered without one would
// reopen an authenticated cluster; the provisioner refuses it instead.
func TestKafkaRoleVarsRefuseATaskWithoutAnAuthenticationStage(t *testing.T) {
	helpers := RoleBuildHelpers{
		DetectRemoteOS: func(context.Context, inventory.Host) (string, string, error) { return "linux", "amd64", nil },
		ResolveArtifact: func(string, string, string, map[string]any) (ResolvedArtifact, error) {
			return ResolvedArtifact{URL: "https://example.test/kafka.tgz", Checksum: "sha512:aa", Version: "4.2.0"}, nil
		},
	}
	if _, err := kafkaRoleVarsFor("broker")(context.Background(), inventory.Host{}, ServiceConfig{Metadata: map[string]any{}}, helpers); err == nil || !strings.Contains(err.Error(), "no authentication stage") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if _, err := kafkaRoleVarsFor("broker")(context.Background(), inventory.Host{}, ServiceConfig{Metadata: map[string]any{"auth_stage": "switch"}}, helpers); err == nil || !strings.Contains(err.Error(), "without broker_password") {
		t.Fatalf("err = %v, want a refusal of a SASL stage without node credentials", err)
	}
	users := []map[string]any{{"name": "decklog", "password": "p"}}
	acls := []map[string]any{{"principal": "User:decklog", "resource_type": "TOPIC", "name": "analytics_events", "pattern": "LITERAL", "operation": "WRITE"}}
	vars, err := kafkaRoleVarsFor("broker")(context.Background(), inventory.Host{}, ServiceConfig{Metadata: map[string]any{
		"auth_stage": "switch", "broker_password": "b", "controller_password": "c", "scram_users": users, "acls": acls,
	}}, helpers)
	if err != nil {
		t.Fatal(err)
	}
	if vars["kafka_auth_stage"] != "switch" || vars["kafka_broker_password"] != "b" || vars["kafka_controller_password"] != "c" {
		t.Fatalf("stage/credentials not passed: %v %v %v", vars["kafka_auth_stage"], vars["kafka_broker_password"], vars["kafka_controller_password"])
	}
	if got, _ := vars["kafka_scram_users"].([]map[string]any); len(got) != 1 {
		t.Fatalf("kafka_scram_users = %v", vars["kafka_scram_users"])
	}
	if got, _ := vars["kafka_acls"].([]map[string]any); len(got) != 1 {
		t.Fatalf("kafka_acls = %v", vars["kafka_acls"])
	}
}
