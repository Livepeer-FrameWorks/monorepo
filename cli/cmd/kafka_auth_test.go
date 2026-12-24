package cmd

import (
	"context"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

const testKafkaSCRAMRoot = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// refuseUnresolvedKafkaStages restores the production behaviour TestMain
// relaxes: a render without a resolved stage fails.
func refuseUnresolvedKafkaStages(t *testing.T) {
	t.Helper()
	previous := kafkaAuthUnresolvedStage
	kafkaAuthUnresolvedStage = ""
	t.Cleanup(func() { kafkaAuthUnresolvedStage = previous })
}

func kafkaAuthTestManifest() *inventory.Manifest {
	manifest := kafkaReleaseManifest()
	manifest.Hosts["svc-1"] = serviceHost("svc-1")
	manifest.Services = map[string]inventory.ServiceConfig{
		"signalman": {Enabled: true, Host: "svc-1"},
		"foghorn":   {Enabled: true, Host: "svc-1"},
	}
	return manifest
}

func TestNextKafkaAuthStageMovesOneStepAndClosesPlaintextOnlyForAuthenticatedClients(t *testing.T) {
	for _, tc := range []struct {
		observed []string
		clients  bool
		want     string
	}{
		{nil, false, kafkaAuthEnforced},
		{[]string{"", ""}, false, kafkaAuthEnforced},
		{[]string{kafkaAuthOpen, kafkaAuthOpen}, true, kafkaAuthListen},
		{[]string{kafkaAuthListen, kafkaAuthOpen}, true, kafkaAuthListen},
		{[]string{kafkaAuthListen, kafkaAuthListen}, false, kafkaAuthSwitch},
		{[]string{kafkaAuthSwitch, kafkaAuthListen}, true, kafkaAuthSwitch},
		{[]string{kafkaAuthSwitch, kafkaAuthSwitch}, false, kafkaAuthSwitch},
		{[]string{kafkaAuthSwitch, kafkaAuthSwitch}, true, kafkaAuthEnforced},
		{[]string{kafkaAuthEnforced, kafkaAuthSwitch}, true, kafkaAuthEnforced},
		{[]string{kafkaAuthEnforced, kafkaAuthSwitch}, false, kafkaAuthSwitch},
		// A node added to an authenticated cluster joins it enforced.
		{[]string{kafkaAuthEnforced, ""}, false, kafkaAuthEnforced},
	} {
		if got := nextKafkaAuthStage(tc.observed, tc.clients); got != tc.want {
			t.Errorf("nextKafkaAuthStage(%v, %v) = %s, want %s", tc.observed, tc.clients, got, tc.want)
		}
	}
}

func TestKafkaRendersRefuseAnUnresolvedAuthenticationStage(t *testing.T) {
	refuseUnresolvedKafkaStages(t)
	manifest := kafkaAuthTestManifest()
	shared := map[string]string{credentials.KafkaSCRAMRootSecretKey: testKafkaSCRAMRoot}
	_, err := buildServiceEnvVars(&orchestrator.Task{Name: "signalman", Type: "signalman", ServiceID: "signalman", Host: "svc-1"}, manifest, map[string]any{}, "", "", shared, nil, "native")
	if err == nil || !strings.Contains(err.Error(), "authentication stage not resolved") {
		t.Fatalf("service env err = %v, want an unresolved stage refusal", err)
	}
	_, err = buildTaskConfig(&orchestrator.Task{Name: "kafka-broker-11", Type: "kafka", ServiceID: "kafka", InstanceID: "11", Host: "kb-1", Phase: orchestrator.PhaseInfrastructure}, manifest, map[string]any{}, false, "", shared, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "authentication stage not resolved") {
		t.Fatalf("broker config err = %v, want an unresolved stage refusal", err)
	}
}

// `cluster init kafka` signs in at the stage the brokers serve: without it the
// role refuses to render and no topic is created or changed.
func TestClusterInitKafkaResolvesTheServedAuthenticationStage(t *testing.T) {
	refuseUnresolvedKafkaStages(t)
	previousObserve, previousInit := observeKafkaAuthStagesFn, initializeKafkaTopicsFn
	t.Cleanup(func() { observeKafkaAuthStagesFn, initializeKafkaTopicsFn = previousObserve, previousInit })
	observeKafkaAuthStagesFn = func(context.Context, *ssh.Pool, *inventory.Manifest, *kafkaClusterView) ([]string, error) {
		return []string{kafkaAuthSwitch}, nil
	}
	manifest := kafkaAuthTestManifest()
	shared := map[string]string{credentials.KafkaSCRAMRootSecretKey: testKafkaSCRAMRoot}
	var config provisioner.ServiceConfig
	initializeKafkaTopicsFn = func(_ context.Context, _ *cobra.Command, m *inventory.Manifest, _ *ssh.Pool, runtimeData map[string]any, _ map[string]string, _ []string) error {
		var err error
		config, err = buildTaskConfig(&orchestrator.Task{Name: "kafka-topic-init", Type: "kafka", ServiceID: "kafka", InstanceID: "11", Host: "kb-1", Phase: orchestrator.PhaseInfrastructure}, m, runtimeData, false, "", shared, nil, nil)
		return err
	}
	if err := initKafka(context.Background(), &cobra.Command{}, &resolvedCluster{Manifest: manifest}, nil); err != nil {
		t.Fatal(err)
	}
	if config.Metadata["auth_stage"] != kafkaAuthSwitch {
		t.Fatalf("auth_stage = %v, want the stage the brokers serve", config.Metadata["auth_stage"])
	}
}

// A service whose cluster serves SASL dials the SASL listener as its own
// principal; the session-revocation reader uses the same identity.
func TestKafkaClientsAuthenticateAsTheirServiceOnTheSASLListener(t *testing.T) {
	refuseUnresolvedKafkaStages(t)
	manifest := kafkaAuthTestManifest()
	shared := map[string]string{credentials.KafkaSCRAMRootSecretKey: testKafkaSCRAMRoot}
	for _, stage := range []string{kafkaAuthOpen, kafkaAuthListen, kafkaAuthSwitch, kafkaAuthEnforced} {
		runtimeData := map[string]any{}
		setKafkaAuthStage(runtimeData, "", stage)
		env, err := buildServiceEnvVars(&orchestrator.Task{Name: "foghorn", Type: "foghorn", ServiceID: "foghorn", Host: "svc-1"}, manifest, runtimeData, "", "", shared, nil, "native")
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if stage == kafkaAuthOpen {
			if env["KAFKA_SASL_USERNAME"] != "" || !strings.Contains(env["KAFKA_BROKERS"], ":9092") {
				t.Fatalf("open: env authenticates before the cluster has a SASL listener: %v", env)
			}
			continue
		}
		password, _ := credentials.DeriveKafkaPassword(testKafkaSCRAMRoot, "foghorn")
		if env["KAFKA_SASL_USERNAME"] != "foghorn" || env["KAFKA_SASL_PASSWORD"] != password {
			t.Fatalf("%s: SASL identity = %q/%q, want foghorn and its derived password", stage, env["KAFKA_SASL_USERNAME"], env["KAFKA_SASL_PASSWORD"])
		}
		for _, key := range []string{"KAFKA_BROKERS", "AUTH_REVOCATION_KAFKA_BROKERS"} {
			for _, broker := range strings.Split(env[key], ",") {
				if !strings.HasSuffix(broker, ":9094") {
					t.Fatalf("%s: %s = %q, want every broker on its SASL listener", stage, key, env[key])
				}
			}
		}
		if _, leaked := env[credentials.KafkaSCRAMRootSecretKey]; leaked {
			t.Fatalf("%s: service env carries the SCRAM root secret", stage)
		}
	}
}

// Each broker carries every service principal and the ACLs that bound it to
// what its code reads and writes; a service cannot write another's topic.
func TestKafkaBrokersCarryEveryPrincipalAndItsBoundedGrants(t *testing.T) {
	manifest := kafkaAuthTestManifest()
	shared := map[string]string{credentials.KafkaSCRAMRootSecretKey: testKafkaSCRAMRoot}
	runtimeData := map[string]any{}
	setKafkaAuthStage(runtimeData, "", kafkaAuthSwitch)
	config, err := buildTaskConfig(&orchestrator.Task{Name: "kafka-broker-11", Type: "kafka", ServiceID: "kafka", InstanceID: "11", Host: "kb-1", Phase: orchestrator.PhaseInfrastructure}, manifest, runtimeData, false, "", shared, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.Metadata["auth_stage"] != kafkaAuthSwitch {
		t.Fatalf("auth_stage = %v", config.Metadata["auth_stage"])
	}
	users, _ := config.Metadata["scram_users"].([]map[string]any)
	var names []string
	for _, user := range users {
		names = append(names, user["name"].(string))
		if user["password"] == "" {
			t.Fatalf("principal %v has no password", user["name"])
		}
	}
	for principal := range kafkaServiceGrants {
		if !slices.Contains(names, principal) {
			t.Fatalf("SCRAM users %v miss %s", names, principal)
		}
	}
	if !slices.Contains(names, kafkaMirrorMakerPrincipal) {
		t.Fatalf("SCRAM users %v miss %s", names, kafkaMirrorMakerPrincipal)
	}
	acls, _ := config.Metadata["acls"].([]map[string]any)
	grants := map[string]bool{}
	for _, acl := range acls {
		grants[acl["principal"].(string)+" "+acl["operation"].(string)+" "+acl["resource_type"].(string)+":"+acl["name"].(string)] = true
	}
	for _, want := range []string{
		"User:decklog WRITE TOPIC:analytics_events",
		"User:periscope-metering WRITE TOPIC:billing.usage_reports",
		"User:purser READ TOPIC:billing.usage_reports",
		"User:purser READ GROUP:purser-ingest",
		"User:foghorn READ TOPIC:domain.events",
		"User:signalman READ GROUP:signalman-",
	} {
		if !grants[want] {
			t.Fatalf("ACLs miss %q", want)
		}
	}
	for _, denied := range []string{
		"User:foghorn WRITE TOPIC:domain.events",
		"User:signalman WRITE TOPIC:analytics_events",
		"User:purser WRITE TOPIC:billing.usage_reports",
		"User:kafka-mirrormaker WRITE TOPIC:analytics_events",
	} {
		if grants[denied] {
			t.Fatalf("ACLs grant %q", denied)
		}
	}
}

// A cluster that never authenticated moves to the stage where services can
// switch to SASL within one release (a listen roll, then a switch roll), and
// closes PLAINTEXT after the service upgrades only once no client still
// connects without SASL.
func TestReleaseMovesAnOpenKafkaClusterToSASLWithoutDroppingPlaintextClients(t *testing.T) {
	cluster := &fakeKafkaCluster{log: &serviceEventLog{}, stages: kafkaAuthOpen}
	var rendered []string
	fake := &serviceReleaseProvisioner{log: cluster.log, afterProvision: cluster.afterProvision, rendered: func(key string, config provisioner.ServiceConfig) {
		rendered = append(rendered, key+"="+config.Metadata["auth_stage"].(string))
	}}
	run := runServiceConvergence(t, kafkaReleaseManifest(), fake, &releaseServiceOps{kafka: cluster}, false)
	if run.err != nil {
		t.Fatalf("run: %v\n%s", run.err, run.out)
	}
	order := []string{"kafka-controller:kc-1", "kafka-controller:kc-2", "kafka-controller:kc-3", "kafka:kb-1", "kafka:kb-2", "kafka:kb-3"}
	var want []string
	for _, stage := range []string{kafkaAuthListen, kafkaAuthSwitch} {
		for _, key := range order {
			want = append(want, key+"="+stage)
		}
	}
	if !slices.Equal(rendered, want) {
		t.Fatalf("rolls = %v, want every node at listen, then every node at switch", rendered)
	}
	if stage, _ := kafkaAuthStage(run.c.runtimeData, ""); stage != kafkaAuthSwitch {
		t.Fatalf("services render with stage %s, want switch", stage)
	}

	previous := kafkaClientsUnauthenticatedFn
	t.Cleanup(func() { kafkaClientsUnauthenticatedFn = previous })
	kafkaClientsUnauthenticatedFn = func(context.Context, *ssh.Pool, *inventory.Manifest) ([]string, error) {
		return []string{"signalman@svc-1"}, nil
	}
	rendered = nil
	if err := run.c.retireKafkaPlaintext(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if len(rendered) != 0 {
		t.Fatalf("PLAINTEXT closed while signalman still used it: %v", rendered)
	}
	kafkaClientsUnauthenticatedFn = func(context.Context, *ssh.Pool, *inventory.Manifest) ([]string, error) { return nil, nil }
	if err := run.c.retireKafkaPlaintext(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	want = nil
	for _, key := range order {
		want = append(want, key+"="+kafkaAuthEnforced)
	}
	if !slices.Equal(rendered, want) {
		t.Fatalf("retirement rolls = %v, want every node at enforced", rendered)
	}
}

// MirrorMaker2 dials every cluster that serves SASL on its SASL listener as
// its own principal, and keeps PLAINTEXT to a cluster that does not yet.
func TestMirrorMakerAuthenticatesToEveryClusterServingSASL(t *testing.T) {
	metadata := map[string]any{
		"target":  map[string]any{"alias": "eu", "region_id": "eu", "bootstrap_servers": "10.88.0.1:9092,10.88.0.2:9092"},
		"sources": []map[string]any{{"alias": "us", "region_id": "us", "bootstrap_servers": "10.88.1.1:9092"}},
	}
	runtimeData := map[string]any{}
	setKafkaAuthStage(runtimeData, "eu", kafkaAuthSwitch)
	setKafkaAuthStage(runtimeData, "us", kafkaAuthOpen)
	if err := addKafkaMirrorMakerAuth(metadata, runtimeData, map[string]string{credentials.KafkaSCRAMRootSecretKey: testKafkaSCRAMRoot}); err != nil {
		t.Fatal(err)
	}
	target := metadata["target"].(map[string]any)
	if target["bootstrap_servers"] != "10.88.0.1:9094,10.88.0.2:9094" || target["sasl_username"] != kafkaMirrorMakerPrincipal || target["sasl_password"] == "" {
		t.Fatalf("target = %v", target)
	}
	source := metadata["sources"].([]map[string]any)[0]
	if source["bootstrap_servers"] != "10.88.1.1:9092" || source["sasl_password"] != nil {
		t.Fatalf("open source = %v, want PLAINTEXT", source)
	}
}

func TestParseKafkaObservedStagesReadsMarkersAndPreAuthFiles(t *testing.T) {
	got := parseKafkaObservedStages("/opt/kafka/config/frameworks-kafka.properties switch\n/opt/kafka/config/frameworks-kafka-controller.properties open\nnoise\n")
	if got["/opt/kafka/config/frameworks-kafka.properties"] != kafkaAuthSwitch || got["/opt/kafka/config/frameworks-kafka-controller.properties"] != kafkaAuthOpen || len(got) != 2 {
		t.Fatalf("parsed = %v", got)
	}
}
