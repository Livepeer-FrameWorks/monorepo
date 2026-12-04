package provisioner

import (
	"context"
	"fmt"
	"testing"

	"frameworks/cli/pkg/inventory"
)

// keyOf renders vars as a generic service role's variables and returns the
// inspection key of a check of them.
func keyOf(t *testing.T, vars map[string]any, tags ...string) string {
	t.Helper()
	prov := &RolePlaybookProvisioner{
		BaseProvisioner: NewBaseProvisioner("bridge", nil),
		RoleName:        "frameworks.infra.service:bridge",
		PlaybookRel:     "playbooks/go_service.yml",
		Builder: func(context.Context, inventory.Host, ServiceConfig, RoleBuildHelpers) (map[string]any, error) {
			return vars, nil
		},
		InspectionVars: serviceInspectionVars,
	}
	render, err := prov.Render(context.Background(), inventory.Host{Name: "core-1", ExternalIP: "192.0.2.10", User: "root"}, ServiceConfig{Mode: "native"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	key, err := render.Key(tags)
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	return key
}

// A kept answer is the answer of the render that asked. A builder reads
// release artifacts through a cache that can change between two renders, so
// the render that names a question is the one that runs it: every key and run
// of one render comes from one call of the builder.
func TestRoleRenderNamesAndRunsOneRender(t *testing.T) {
	builds := 0
	prov := &RolePlaybookProvisioner{
		BaseProvisioner: NewBaseProvisioner("vmagent", nil),
		RoleName:        "frameworks.infra.prometheus_stack",
		PlaybookRel:     "playbooks/prometheus_stack.yml",
		Builder: func(context.Context, inventory.Host, ServiceConfig, RoleBuildHelpers) (map[string]any, error) {
			builds++
			// The second build misses the artifact the first resolved.
			vars := map[string]any{"vmagent_port": 8429}
			if builds == 1 {
				vars["vmagent_artifact_url"] = "https://releases.example/vmagent-v1.2.3.tar.gz"
			}
			return vars, nil
		},
	}
	host := inventory.Host{Name: "core-1", ExternalIP: "192.0.2.10", User: "root"}
	render, err := prov.Render(context.Background(), host, ServiceConfig{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	check, err := render.Key(nil)
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	again, err := render.Key(nil)
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	if check != again || builds != 1 {
		t.Fatalf("one render built its variables %d time(s) and named itself %q then %q; want one build and one name", builds, check, again)
	}
	held, ok := render.(*roleRender)
	if !ok || held.vars["vmagent_artifact_url"] == nil {
		t.Fatalf("the render does not run with the variables it is named by: %#v", render)
	}

	other, err := prov.Render(context.Background(), host, ServiceConfig{})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if otherKey, _ := other.Key(nil); otherKey == check { //nolint:errcheck // an empty key differs too
		t.Fatal("a render with other variables has the same name")
	}
}

// Every render issues a new bootstrap gRPC leaf, and the role writes it only
// when the pair on the host is unusable: a check asks the same question
// whatever the bytes of the leaf. The key must not change with them, or no
// answer to a check of a gRPC service could ever be reused.
func TestInspectionKeyDoesNotChangeWithAFreshlyIssuedLeaf(t *testing.T) {
	native := func(render int, ca string) map[string]any {
		return map[string]any{
			"go_service_name":                   "bridge",
			"go_service_env":                    map[string]any{"GRPC_TLS_CERT_PATH": "/etc/frameworks/pki/services/bridge/tls.crt"},
			"go_service_internal_ca_bundle_pem": ca,
			"go_service_internal_tls_cert_pem":  fmt.Sprintf("-----BEGIN CERTIFICATE-----\nrender %d\n", render),
			"go_service_internal_tls_key_pem":   fmt.Sprintf("-----BEGIN EC PRIVATE KEY-----\nrender %d\n", render),
		}
	}
	if keyOf(t, native(1, "ca-a")) != keyOf(t, native(2, "ca-a")) {
		t.Error("the key changed with the bytes of the issued leaf")
	}
	if keyOf(t, native(1, "ca-a")) == keyOf(t, native(1, "ca-b")) {
		t.Error("the key must change with the CA bundle the role verifies the installed pair against")
	}
	withoutLeaf := native(1, "ca-a")
	delete(withoutLeaf, "go_service_internal_tls_cert_pem")
	delete(withoutLeaf, "go_service_internal_tls_key_pem")
	if keyOf(t, native(1, "ca-a")) == keyOf(t, withoutLeaf) {
		t.Error("the key must tell a render with a leaf from one without")
	}

	compose := func(render int) map[string]any {
		return map[string]any{
			"compose_stack_name": "bridge",
			"compose_stack_pki": map[string]any{
				"ca_bundle_pem": "ca-a",
				"cert_path":     "/etc/frameworks/pki/services/bridge/tls.crt",
				"cert_pem":      fmt.Sprintf("cert render %d", render),
				"key_pem":       fmt.Sprintf("key render %d", render),
			},
		}
	}
	first := compose(1)
	if keyOf(t, first) != keyOf(t, compose(2)) {
		t.Error("the key changed with the bytes of the issued leaf in docker mode")
	}
	if pem := first["compose_stack_pki"].(map[string]any)["cert_pem"]; pem != "cert render 1" {
		t.Errorf("computing the key changed the role variables: cert_pem = %q", pem)
	}
}

// The key names everything else a check depends on.
func TestInspectionKeyChangesWithWhatACheckReads(t *testing.T) {
	base := map[string]any{"go_service_name": "bridge", "go_service_version": "v0.3.17", "go_service_env": map[string]any{"LOG_LEVEL": "info"}}
	other := map[string]any{"go_service_name": "bridge", "go_service_version": "v0.3.17", "go_service_env": map[string]any{"LOG_LEVEL": "debug"}}
	if keyOf(t, base) == keyOf(t, other) {
		t.Error("a changed env value must change the key")
	}
	if keyOf(t, base) == keyOf(t, base, "init") {
		t.Error("another tag selection must change the key")
	}
	if keyOf(t, base, "configure", "install") != keyOf(t, base, "install", "configure") {
		t.Error("the order tags are named in must not change the key")
	}
}
