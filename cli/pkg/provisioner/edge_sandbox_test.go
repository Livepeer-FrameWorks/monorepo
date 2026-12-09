package provisioner

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const helmsmanRoleDir = "ansible/collections/ansible_collections/frameworks/infra/roles/helmsman/"

// unitDirectives returns every "Key=value" line of a systemd unit (template),
// keyed by directive, in file order.
func unitDirectives(unit string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(unit, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") || strings.HasPrefix(line, "{") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[key] = append(out[key], value)
	}
	return out
}

// requireDirectives fails for every directive whose last value differs from
// want; an empty want value requires the directive with an empty value.
func requireDirectives(t *testing.T, name string, directives map[string][]string, want map[string]string) {
	t.Helper()
	for key, value := range want {
		values, ok := directives[key]
		if !ok {
			t.Errorf("%s: missing %s=%s", name, key, value)
			continue
		}
		if got := values[len(values)-1]; got != value {
			t.Errorf("%s: %s=%q, want %q", name, key, got, value)
		}
	}
}

// roleDefaultList reads a list default of a role.
func roleDefaultList(t *testing.T, roleDir, name string) []string {
	t.Helper()
	var defaults map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, roleDir+"defaults/main.yml")), &defaults); err != nil {
		t.Fatal(err)
	}
	raw, ok := defaults[name].([]any)
	if !ok {
		t.Fatalf("%sdefaults/main.yml has no list %s", roleDir, name)
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		out = append(out, stringValue(item))
	}
	return out
}

// The process-wide sandbox both edge units share: no privilege gain, no
// capabilities, a read-only system with private /tmp, and no access to kernel
// tunables, modules, logs, cgroup writes, namespaces or the host name.
var edgeUnitBaseline = map[string]string{
	"NoNewPrivileges":         "yes",
	"CapabilityBoundingSet":   "",
	"ProtectSystem":           "strict",
	"PrivateTmp":              "yes",
	"ProtectKernelTunables":   "yes",
	"ProtectKernelModules":    "yes",
	"ProtectKernelLogs":       "yes",
	"ProtectControlGroups":    "yes",
	"ProtectHostname":         "yes",
	"ProtectProc":             "invisible",
	"RestrictSUIDSGID":        "yes",
	"RestrictNamespaces":      "yes",
	"RestrictRealtime":        "yes",
	"LockPersonality":         "yes",
	"RestrictAddressFamilies": "AF_UNIX AF_INET AF_INET6 AF_NETLINK",
	"SystemCallArchitectures": "native",
	"SystemCallErrorNumber":   "EPERM",
}

// MistServer runs untrusted media and, through ts-exec and process inputs,
// commands. Its unit leaves the system read-only, so the shared account's
// binaries (Helmsman's and its own) cannot be replaced from inside Mist, and
// hides the secrets and state only Helmsman and Caddy use. Devices stay
// unrestricted: NVIDIA, VAAPI/QSV, OpenVINO and capture devices must open.
func TestMistserverUnitSandboxesMist(t *testing.T) {
	unit := readRepoFile(t, mistserverRoleDir+"templates/mistserver.service.j2")
	directives := unitDirectives(unit)
	want := map[string]string{"ProtectHome": "read-only"}
	for key, value := range edgeUnitBaseline {
		want[key] = value
	}
	requireDirectives(t, "mistserver.service.j2", directives, want)

	for _, forbidden := range []string{"PrivateDevices", "DevicePolicy", "DeviceAllow", "ProtectClock", "MemoryDenyWriteExecute", "PrivateUsers"} {
		if _, ok := directives[forbidden]; ok {
			t.Errorf("mistserver.service.j2 sets %s, which restricts device access or the JIT code GPU and ONNX runtimes generate", forbidden)
		}
	}
	filters := directives["SystemCallFilter"]
	if len(filters) != 1 || !strings.HasPrefix(filters[0], "~") {
		t.Errorf("mistserver.service.j2 SystemCallFilter=%q, want one deny list", filters)
	} else {
		denied := strings.Fields(strings.TrimPrefix(filters[0], "~"))
		for _, group := range []string{"@module", "@mount", "@raw-io", "@reboot", "@swap", "@obsolete", "@cpu-emulation"} {
			if !slices.Contains(denied, group) {
				t.Errorf("mistserver.service.j2 SystemCallFilter does not deny %s", group)
			}
		}
	}

	if !slices.Contains(directives["ReadWritePaths"], "{{ mistserver_config_file }}") {
		t.Errorf("mistserver.service.j2 must keep the controller config writable; ReadWritePaths=%q", directives["ReadWritePaths"])
	}
	if !strings.Contains(unit, "{% for path in mistserver_read_write_paths %}\nReadWritePaths=-{{ path }}") {
		t.Error("mistserver.service.j2 does not render mistserver_read_write_paths as ReadWritePaths")
	}
	if !strings.Contains(unit, "{% for path in mistserver_inaccessible_paths %}\nInaccessiblePaths=-{{ path }}") {
		t.Error("mistserver.service.j2 does not render mistserver_inaccessible_paths as InaccessiblePaths")
	}
	for _, path := range roleDefaultList(t, mistserverRoleDir, "mistserver_read_write_paths") {
		if strings.HasPrefix(path, "/opt") || strings.HasPrefix(path, "/etc") || strings.HasPrefix(path, "/usr") {
			t.Errorf("mistserver_read_write_paths makes %s writable for MistServer", path)
		}
	}
	hidden := roleDefaultList(t, mistserverRoleDir, "mistserver_inaccessible_paths")
	for _, path := range []string{"/etc/frameworks", "/var/lib/frameworks/helmsman", "/etc/caddy", "/var/lib/caddy", "/run/caddy"} {
		if !slices.Contains(hidden, path) {
			t.Errorf("mistserver_inaccessible_paths does not hide %s from MistServer", path)
		}
	}
	defaults := readRepoFile(t, mistserverRoleDir+"defaults/main.yml")
	if !regexp.MustCompile(`(?m)^mistserver_env_file: /etc/frameworks/`).MatchString(defaults) {
		t.Fatal("the env file moved out of /etc/frameworks; recheck that systemd reads it before the namespace hides it")
	}
}

const edgeMistRunScript = "edge/rootfs/etc/s6-overlay/s6-rc.d/mistserver/run"

// mistConfiguredUnitEnv returns the MIST_CONFIGURED_* assignments of a unit's
// Environment= lines.
func mistConfiguredUnitEnv(unit string) map[string]string {
	out := map[string]string{}
	for _, value := range unitDirectives(unit)["Environment"] {
		name, assigned, ok := strings.Cut(value, "=")
		if ok && strings.HasPrefix(name, "MIST_CONFIGURED_") {
			out[name] = assigned
		}
	}
	return out
}

// mistConfiguredRunEnv returns the MIST_CONFIGURED_* exports of an s6 run
// script; an export of "${NAME:-value}" counts as value, the one Mist gets
// when the container sets none.
func mistConfiguredRunEnv(script string) map[string]string {
	out := map[string]string{}
	for _, match := range regexp.MustCompile(`(?m)^export (MIST_CONFIGURED_[A-Z_]+)=(.*)$`).FindAllStringSubmatch(script, -1) {
		value := strings.Trim(match[2], `"`)
		if fallback := regexp.MustCompile(`^\$\{` + match[1] + `:-(.*)\}$`).FindStringSubmatch(value); fallback != nil {
			value = fallback[1]
		}
		out[match[1]] = value
	}
	return out
}

// Mist starts every command from its configuration (ts-exec sources, the
// FFMPEG process, executable triggers) through MistUtilSandbox when its
// environment sets a sandbox. Native units and the edge image give Mist the
// same policy: read the system, the TLS, font, name-service and GPU driver
// configuration and the demo media folder; write nothing; no network; the
// helper's default devices, which keep every GPU, capture and accelerator node
// open; and optional, so an edge whose kernel lacks Landlock keeps its sources
// running with Mist's warning.
func TestEdgeMistConfinesConfiguredCommands(t *testing.T) {
	unitEnv := mistConfiguredUnitEnv(readRepoFile(t, mistserverRoleDir+"templates/mistserver.service.j2"))
	imageEnv := mistConfiguredRunEnv(readRepoFile(t, edgeMistRunScript))
	for name, env := range map[string]map[string]string{"mistserver.service.j2": unitEnv, edgeMistRunScript: imageEnv} {
		want := map[string]string{"MIST_CONFIGURED_NET": "none", "MIST_CONFIGURED_SANDBOX": "optional"}
		for key, value := range want {
			if env[key] != value {
				t.Errorf("%s: %s=%q, want %q", name, key, env[key], value)
			}
		}
		for _, absent := range []string{"MIST_CONFIGURED_WRITE_PATHS", "MIST_CONFIGURED_DEVICES"} {
			if value, ok := env[absent]; ok {
				t.Errorf("%s sets %s=%q; configured commands write only to their pipes, and the helper's default devices keep hardware encoders open", name, absent, value)
			}
		}
		if env["MIST_CONFIGURED_READ_PATHS"] == "" {
			t.Errorf("%s sets no MIST_CONFIGURED_READ_PATHS", name)
			continue
		}
		read := strings.Split(env["MIST_CONFIGURED_READ_PATHS"], ":")
		for _, path := range []string{"/usr", "/lib", "/lib64", "/bin", "/etc/ld.so.cache", "/etc/ssl", "/etc/fonts", "/etc/OpenCL", "/etc/vulkan", "/var/lib/frameworks/demo"} {
			if !slices.Contains(read, path) {
				t.Errorf("%s: MIST_CONFIGURED_READ_PATHS %q does not grant %s", name, env["MIST_CONFIGURED_READ_PATHS"], path)
			}
		}
		protected := append(roleDefaultList(t, mistserverRoleDir, "mistserver_inaccessible_paths"),
			"/etc/mistserver.conf", "/etc/frameworks/mistserver.conf", "/opt/frameworks", "/dev/shm", "/proc/1",
			"/tmp/mist_thumbs", "/data/state", "/data/storage", "/var/lib/frameworks/edge-storage")
		for _, path := range read {
			for _, secret := range protected {
				if path == "" || path == secret || strings.HasPrefix(secret, strings.TrimSuffix(path, "/")+"/") {
					t.Errorf("%s: MIST_CONFIGURED_READ_PATHS grants %q, which opens %s to configured commands", name, path, secret)
				}
			}
		}
	}
	if unitEnv["MIST_CONFIGURED_READ_PATHS"] != imageEnv["MIST_CONFIGURED_READ_PATHS"] {
		t.Errorf("native and container edges read different paths:\n unit  %q\n image %q", unitEnv["MIST_CONFIGURED_READ_PATHS"], imageEnv["MIST_CONFIGURED_READ_PATHS"])
	}
}

// Helmsman keeps write access to exactly what it updates: the install root
// (its own binary, MistServer and Caddy), /etc/frameworks, the Caddyfile
// directory, its state and the media storage.
func TestHelmsmanUnitSandboxesHelmsman(t *testing.T) {
	unit := readRepoFile(t, helmsmanRoleDir+"templates/helmsman.service.j2")
	directives := unitDirectives(unit)
	want := map[string]string{
		"ProtectHome":            "yes",
		"PrivateDevices":         "yes",
		"ProtectClock":           "yes",
		"MemoryDenyWriteExecute": "yes",
		"SystemCallFilter":       "@system-service",
	}
	for key, value := range edgeUnitBaseline {
		want[key] = value
	}
	requireDirectives(t, "helmsman.service.j2", directives, want)
	if !strings.Contains(unit, "{% for path in helmsman_effective_read_write_paths %}\nReadWritePaths=-{{ path }}") {
		t.Error("helmsman.service.j2 does not render helmsman_effective_read_write_paths as ReadWritePaths")
	}
	configure := readRepoFile(t, helmsmanRoleDir+"tasks/configure.yml")
	for _, source := range []string{
		"helmsman_install_dir | dirname",
		"helmsman_env_file | dirname",
		"helmsman_enroll_env_file | dirname",
		"helmsman_state_dir",
		"helmsman_effective_trigger_wal_dir",
		"helmsman_caddy_config_path | dirname",
		"HELMSMAN_STORAGE_LOCAL_PATH",
	} {
		if !strings.Contains(configure, source) {
			t.Errorf("helmsman_effective_read_write_paths does not cover %s", source)
		}
	}
}

// MistServer writes thumbnails under /tmp/mist_thumbs and hands Helmsman their
// paths to upload. With a private /tmp each, Helmsman finds none of them, so
// the two units share one private /tmp that no other process sees.
func TestHelmsmanSharesMistTmp(t *testing.T) {
	directives := unitDirectives(readRepoFile(t, helmsmanRoleDir+"templates/helmsman.service.j2"))
	if !slices.Contains(directives["JoinsNamespaceOf"], "frameworks-mistserver.service") {
		t.Fatalf("helmsman.service.j2 must join MistServer's private /tmp; JoinsNamespaceOf=%q", directives["JoinsNamespaceOf"])
	}
}

// The caddy group opens Caddy's admin socket and the TLS keys. The Helmsman
// unit grants it to Helmsman alone; account membership would extend it to
// MistServer, which runs under the same account.
func TestHelmsmanCaddyGroupIsGrantedByTheUnitOnly(t *testing.T) {
	account := roleTaskByName(t, helmsmanRoleDir+"tasks/install-linux.yml", "Ensure frameworks user")
	user, _ := account["ansible.builtin.user"].(map[string]any)
	if _, ok := user["groups"]; ok {
		t.Fatalf("the Helmsman account task adds supplementary groups to the shared account: %v", user)
	}
	remove := roleTaskByName(t, helmsmanRoleDir+"tasks/install-linux.yml", "Remove the account from the groups the Helmsman unit grants")
	command, _ := remove["ansible.builtin.command"].(map[string]any)
	argv, _ := command["argv"].([]any)
	if len(argv) < 2 || stringValue(argv[0]) != "gpasswd" || stringValue(argv[1]) != "--delete" {
		t.Fatalf("group removal does not run gpasswd --delete: %v", remove)
	}
	unit := readRepoFile(t, helmsmanRoleDir+"templates/helmsman.service.j2")
	if !strings.Contains(unit, "SupplementaryGroups={{ helmsman_extra_groups }}") {
		t.Fatal("helmsman.service.j2 no longer grants helmsman_extra_groups")
	}
	native := readRepoFile(t, edgeRoleDir+"tasks/install-native-linux.yml")
	if got := strings.Count(native, "helmsman_extra_groups: caddy"); got != 4 {
		t.Fatalf("install-native-linux.yml passes helmsman_extra_groups to %d of the four Helmsman lifecycle paths; the unit is rendered by configure", got)
	}
	if got := strings.Count(native, "helmsman_caddy_admin_socket: /run/caddy/admin.sock"); got != 4 {
		t.Fatalf("install-native-linux.yml passes the Caddy admin socket to %d of the four Helmsman lifecycle paths", got)
	}
	if got := strings.Count(native, "mistserver_read_write_paths:"); got != 1 || !strings.Contains(native, "mistserver_read_write_paths:\n      - \"{{ edge_storage_local_path }}\"") {
		t.Fatalf("install-native-linux.yml must give the MistServer unit write access to the edge storage path")
	}
}

// vmagent runs under the shared account, so a MistServer process could reach
// the host through /proc/<vmagent>/root unless vmagent's own view is read-only
// and hides the same secrets.
func TestEdgeVMAgentUnitIsSandboxed(t *testing.T) {
	task := roleTaskByName(t, edgeRoleDir+"tasks/install-native-linux-vmagent.yml", "Render vmagent systemd unit")
	content := stringValue(task["ansible.builtin.copy"].(map[string]any)["content"])
	directives := unitDirectives(content)
	want := map[string]string{
		"ProtectHome":            "yes",
		"PrivateDevices":         "yes",
		"MemoryDenyWriteExecute": "yes",
		"SystemCallFilter":       "@system-service",
		"ReadWritePaths":         "/opt/frameworks/vmagent-edge/vmagent-remotewrite-data",
	}
	for key, value := range edgeUnitBaseline {
		want[key] = value
	}
	requireDirectives(t, "frameworks-vmagent-edge.service", directives, want)
	hidden := strings.Join(directives["InaccessiblePaths"], " ")
	for _, path := range []string{"/etc/frameworks/helmsman.env", "/etc/frameworks/helmsman-enroll.env", "/etc/frameworks/mistserver.env", "/etc/frameworks/certs", "/var/lib/frameworks/helmsman", "/etc/caddy", "/var/lib/caddy", "/run/caddy"} {
		if !strings.Contains(hidden, "-"+path) {
			t.Errorf("frameworks-vmagent-edge.service does not hide %s", path)
		}
	}
}

// Caddy's admin API reconfigures every route. On native Linux edges it
// listens on a unix socket in a directory only the caddy group can enter;
// port 2019 serves the metrics vmagent scrapes and nothing else.
func TestNativeLinuxEdgeCaddyAdminIsNotOnTCP(t *testing.T) {
	tmpl := readRepoFile(t, edgeRoleDir+"templates/Caddyfile.native.j2")
	linux := tmpl
	if _, after, ok := strings.Cut(tmpl, "{% else %}"); ok {
		linux = after
	} else {
		t.Fatal("Caddyfile.native.j2 has no Linux branch for the admin endpoint")
	}
	linuxAdmin, _, _ := strings.Cut(linux, "{% endif %}")
	if !strings.Contains(linuxAdmin, "admin unix//run/caddy/admin.sock|0660") || strings.Contains(linuxAdmin, "localhost:2019") {
		t.Fatalf("Caddyfile.native.j2 Linux admin endpoint is not the unix socket:\n%s", linuxAdmin)
	}
	// A site address only names the host Caddy answers; bind keeps the
	// listener on loopback.
	if !strings.Contains(tmpl, "http://127.0.0.1:2019 {\n    bind 127.0.0.1\n    handle /metrics {\n        metrics\n    }\n    respond 404\n}") {
		t.Fatalf("Caddyfile.native.j2 does not serve metrics alone on 127.0.0.1:2019:\n%s", tmpl)
	}

	caddy := readRepoFile(t, edgeRoleDir+"tasks/install-native-linux-caddy.yml")
	if !strings.Contains(caddy, "admin unix//run/caddy/admin.sock|0660") {
		t.Error("install-native-linux-caddy.yml does not move an installed Caddyfile's admin API to the socket")
	}
	if !strings.Contains(caddy, "http://127.0.0.1:2019 {\n          bind 127.0.0.1\n") {
		t.Error("install-native-linux-caddy.yml adds a metrics site that listens on every interface")
	}

	// The MistServer unit hides a directory only when it exists as MistServer
	// starts, so the native install creates them before its first start.
	native := readRepoFile(t, edgeRoleDir+"tasks/install-native-linux.yml")
	paths := strings.Index(native, "import_tasks: install-native-linux-paths.yml")
	service := strings.Index(native, "tasks_from: service.yml")
	if paths < 0 || service < 0 || paths > service {
		t.Fatal("install-native-linux.yml must create the hidden directories before it starts MistServer")
	}
	created := readRepoFile(t, edgeRoleDir+"tasks/install-native-linux-paths.yml")
	if !strings.Contains(created, "d /run/caddy 0750 caddy caddy -") {
		t.Error("install-native-linux-paths.yml does not keep /run/caddy across boots")
	}
	for _, path := range roleDefaultList(t, mistserverRoleDir, "mistserver_inaccessible_paths") {
		if path != "/etc/frameworks" && !strings.Contains(created, "path: "+path) {
			t.Errorf("install-native-linux-paths.yml does not create %s, which the MistServer unit hides", path)
		}
	}
	move := roleTaskByName(t, edgeRoleDir+"tasks/install-native-linux-caddy.yml", "Move the Caddy admin API of the installed Caddyfile to its unix socket")
	if !slices.Equal(notifyTopics(move), []string{"edge caddy reload"}) {
		t.Fatalf("the admin move notifies %v, want the reload that loads it into the running Caddy", notifyTopics(move))
	}
	tcpReload := roleTaskByName(t, edgeRoleDir+"handlers/main.yml", "Edge caddy reload through the TCP admin API")
	command, _ := tcpReload["ansible.builtin.command"].(map[string]any)
	argv, _ := command["argv"].([]any)
	if tcpReload["listen"] != "edge caddy reload" || !slices.Contains(argv, any("--address")) || !slices.Contains(argv, any("localhost:2019")) {
		t.Fatalf("the reload handler cannot reach a running Caddy whose admin API is still on TCP: listen %v, argv %v", tcpReload["listen"], argv)
	}
}
