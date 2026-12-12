package cmd

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/system"
)

func TestKafkaDiagnosticCommandsUseNativeRuntimeByDefault(t *testing.T) {
	checks := kafkaDiagnosticCommands("native", kafkaLocalBootstrap(inventory.Host{Name: "kafka-1", WireguardIP: "10.88.0.7"}, 19092))
	if len(checks) != 4 {
		t.Fatalf("checks = %d, want 4", len(checks))
	}
	for _, check := range checks {
		if !strings.Contains(check.Command, "$s $e /opt/kafka/bin/") || strings.Contains(check.Command, "docker") {
			t.Fatalf("native diagnostic uses retired container path: %q", check.Command)
		}
		// The broker listener binds the host's WireGuard address only; a
		// broker that records its admin bootstrap (SASL) is dialed there.
		if !strings.HasPrefix(check.Command, kafkaAdminPrelude("10.88.0.7:19092")) || !strings.Contains(check.Command, `--bootstrap-server "$b" $a `) {
			t.Fatalf("diagnostic does not dial the broker's admin listener: %q", check.Command)
		}
	}
	if !strings.Contains(checks[2].Command, "--describe --all-groups") {
		t.Fatalf("consumer lag diagnostic missing: %q", checks[2].Command)
	}
}

func TestKafkaDiagnosticCommandsRetainExplicitDockerCompatibility(t *testing.T) {
	checks := kafkaDiagnosticCommands("docker", "127.0.0.1:9092")
	for _, check := range checks {
		args, ok := strings.CutPrefix(check.Command, "if docker version >/dev/null 2>&1; then docker ")
		if !ok || !strings.HasPrefix(args, "compose -f /opt/frameworks/kafka/docker-compose.yml exec -T kafka ") {
			t.Fatalf("docker diagnostic command = %q", check.Command)
		}
		args, _, _ = strings.Cut(args, "; else ")
		if check.Command != system.DockerCommand(args) {
			t.Fatalf("docker diagnostic command %q lacks the sudo fallback", check.Command)
		}
	}
}

func TestGeoIPServiceRestartCommandFallsBackToSudoThenSystemd(t *testing.T) {
	got := geoIPServiceRestartCommand("foghorn")
	want := system.DockerCommand("restart frameworks-foghorn") + " || systemctl restart frameworks-foghorn"
	if got != want {
		t.Fatalf("restart command = %q, want %q", got, want)
	}
}

func TestDiagnosticCommandErrorPrefersStderrOverExpandedCommandError(t *testing.T) {
	result := &ssh.CommandResult{ExitCode: 255, Stderr: "ssh: connect: operation not permitted"}
	got := diagnosticCommandError(result, errors.New("ssh host: \"very large generated probe\" exited 255"))
	if got != "exit 255 (ssh: connect: operation not permitted)" {
		t.Fatalf("diagnosticCommandError() = %q", got)
	}
}

func TestMediaDiagnosticHostServicesIncludesAliasedMediaServices(t *testing.T) {
	manifest := &inventory.Manifest{
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":          {Enabled: true, Deploy: "foghorn", Hosts: []string{"regional-eu-1", "regional-eu-2"}},
			"chandler-us":         {Enabled: true, Deploy: "chandler", Host: "regional-us-1"},
			"livepeer-gateway-us": {Enabled: true, Deploy: "livepeer-gateway", Hosts: []string{"regional-us-1"}},
			"bridge":              {Enabled: true, Hosts: []string{"regional-eu-1"}},
			"periscope-metering":  {Enabled: true, Host: "central-eu-1"},
			"grafana":             {Enabled: true, Host: "central-eu-1"},
		},
	}

	got := mediaDiagnosticHostServices(manifest)
	for host, service := range map[string]string{
		"regional-eu-1": "foghorn",
		"regional-eu-2": "foghorn",
		"regional-us-1": "chandler",
	} {
		if !slices.Contains(got[host], service) {
			t.Fatalf("expected %s on %s, got %#v", service, host, got[host])
		}
	}
	if !slices.Contains(got["regional-us-1"], "livepeer-gateway") {
		t.Fatalf("expected livepeer-gateway on regional-us-1, got %#v", got["regional-us-1"])
	}
	if !slices.Contains(got["central-eu-1"], "periscope-metering") {
		t.Fatalf("expected periscope-metering on central-eu-1, got %#v", got["central-eu-1"])
	}
	if slices.Contains(got["central-eu-1"], "grafana") {
		t.Fatalf("unexpected grafana diagnostic on central-eu-1: %#v", got["central-eu-1"])
	}
}

func TestMediaDiagnosticPortsIncludesPeriscopeMetering(t *testing.T) {
	if !slices.Contains(mediaDiagnosticPorts(), 18021) {
		t.Fatalf("diagnostic ports missing periscope-metering: %v", mediaDiagnosticPorts())
	}
}

func TestCommodoreStreamDiagnosticSQLRequiresSafeStreamID(t *testing.T) {
	if got := commodoreStreamDiagnosticSQL(safeDiagnosticValue("bad'; DROP TABLE streams; --"), "tenant"); got != "" {
		t.Fatalf("expected unsafe stream id to disable SQL probe, got %q", got)
	}
	got := commodoreStreamDiagnosticSQL(
		safeDiagnosticValue("9310e633-1612-4cfa-9752-597bca644405"),
		safeDiagnosticValue("ae0e8171-58bc-4c02-9a5c-0412137d8707"),
	)
	if got == "" {
		t.Fatal("expected SQL probe for safe stream and tenant IDs")
	}
	if !strings.Contains(got, "9310e633-1612-4cfa-9752-597bca644405") || !strings.Contains(got, "ae0e8171-58bc-4c02-9a5c-0412137d8707") {
		t.Fatalf("SQL probe missing filter values: %s", got)
	}
}

func TestMediaDiagnosticScriptRunsDatabaseProbesForExactServices(t *testing.T) {
	script := mediaDiagnosticScript(
		[]string{"commodore", "quartermaster"},
		[]int{18002, 18004},
		diagnoseOptions{StreamID: "9310e633-1612-4cfa-9752-597bca644405", TenantID: "ae0e8171-58bc-4c02-9a5c-0412137d8707"},
	)

	for _, want := range []string{
		"printf '%s\\n' 'commodore' 'quartermaster' | grep -qx quartermaster",
		"printf '%s\\n' 'commodore' 'quartermaster' | grep -qx commodore",
		"== quartermaster media placement snapshot ==",
		"== commodore stream row ==",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("diagnostic script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "|nan|inf|") {
		t.Fatal("bare inf log filter also matches every info-level record")
	}
	if strings.Contains(script, "|signalman|decklog|") {
		t.Fatal("service names in the filter match every journal prefix for that unit")
	}
	if !strings.Contains(script, "(nan|inf)([^[:alnum:]_]|$)") {
		t.Fatal("diagnostic script must retain boundary-aware NaN/Inf detection")
	}
}

func TestPublisherDiagnosticsRequireTenantAndExcludeCredentials(t *testing.T) {
	const tenant = "11111111-1111-1111-1111-111111111111"
	const stream = "22222222-2222-2222-2222-222222222222"
	if foghornPublisherDiagnosticSQL(stream, "") != "" || foghornPublisherDiagnosticSQL("", tenant) != "" || foghornPublisherDiagnosticSQL(stream, "tenant'; DROP TABLE") != "" {
		t.Fatal("publisher diagnostic accepted an unscoped or unsafe query")
	}
	sql := foghornPublisherDiagnosticSQL(stream, tenant)
	for _, scope := range []string{"object.tenant_id='" + tenant + "'", "session.tenant_id='" + tenant + "'", "session.stream_id='" + stream + "'", "source_revision", "lease_release_pending", "valid_until", "default_transaction_read_only"} {
		if !strings.Contains(sql, scope) {
			t.Fatalf("missing publisher diagnostic scope/fact: %s", scope)
		}
	}
	for _, secret := range []string{"publishing_credential_sha256", "push_targets", "decklog_trigger", ".payload"} {
		if strings.Contains(sql, secret) {
			t.Fatalf("publisher diagnostic exposed protected field %s", secret)
		}
	}
	script := mediaDiagnosticScript([]string{"foghorn"}, []int{18029}, diagnoseOptions{StreamID: stream, TenantID: tenant})
	if !strings.Contains(script, "FOGHORN_SQL=") || !strings.Contains(script, "tenant-scoped publisher authority and executions") {
		t.Fatal("media diagnostic did not execute the publisher probe")
	}
}
