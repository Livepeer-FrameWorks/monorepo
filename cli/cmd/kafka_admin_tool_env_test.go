package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runKafkaAdminCommandLocally runs a remote Kafka admin command in a local
// shell. /opt/kafka/bin and the admin bootstrap file point into dir, and a
// sudo stub on PATH clears the environment the way sudo's env_reset does.
// Every fake tool prints the JMX and heap settings it received.
func runKafkaAdminCommandLocally(t *testing.T, command string, withBootstrapFile bool) string {
	t.Helper()
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	stubDir := filepath.Join(dir, "stubs")
	for _, d := range []string{binDir, stubDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tool := "#!/bin/sh\necho \"tool=$(basename \"$0\") jmx=[${KAFKA_JMX_OPTS-unset}] port=[${JMX_PORT-unset}] heap=[${KAFKA_HEAP_OPTS-unset}]\"\n"
	for _, name := range []string{"kafka-topics.sh", "kafka-metadata-quorum.sh", "kafka-get-offsets.sh", "kafka-consumer-groups.sh", "kafka-broker-api-versions.sh"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(tool), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sudo := "#!/bin/sh\n[ \"$1\" = -n ] && shift\nexec /usr/bin/env -i PATH=\"$PATH\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(stubDir, "sudo"), []byte(sudo), 0o755); err != nil {
		t.Fatal(err)
	}
	bootstrap := filepath.Join(dir, "admin.bootstrap")
	if withBootstrapFile {
		if err := os.WriteFile(bootstrap, []byte("10.88.0.7:9094\n--command-config /x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	command = strings.ReplaceAll(command, "/opt/kafka/bin", binDir)
	command = strings.ReplaceAll(command, kafkaAdminBootstrapFile, bootstrap)
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = []string{"PATH=" + stubDir + ":/usr/bin:/bin", "KAFKA_JMX_OPTS=", "JMX_PORT=9999"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("command failed: %v\n%s", err, out)
	}
	return string(out)
}

// Without KAFKA_JMX_OPTS kafka-run-class.sh enables com.sun.management.jmxremote,
// and the JVM's local JMX connector then listens on an ephemeral port on every
// interface for as long as the tool runs. Every admin tool the CLI runs on a
// host must receive the headless setting, also behind sudo.
func TestKafkaAdminToolsRunWithoutRemoteJMX(t *testing.T) {
	const wantJMX = "jmx=[-Djava.awt.headless=true] port=[]"
	commands := map[string]string{
		"diagnose":       kafkaDiagnosticCommands("native", "10.88.0.7:9092")[0].Command,
		"quorum":         kafkaToolCommand("native", "10.88.0.7:9092", "kafka-metadata-quorum", "describe --status"),
		"mirror offsets": kafkaEndOffsetsCommand("native", "10.88.0.7:9092", []string{"domain.events"}),
		"release health": fmt.Sprintf(kafkaReleaseHealthScript, kafkaAdminPrelude("10.88.0.7:9092")),
	}
	for name, command := range commands {
		for _, sudo := range []bool{false, true} {
			out := runKafkaAdminCommandLocally(t, command, sudo)
			lines := 0
			for line := range strings.SplitSeq(out, "\n") {
				if !strings.HasPrefix(line, "tool=") {
					continue
				}
				lines++
				if !strings.Contains(line, wantJMX) {
					t.Errorf("%s (sudo=%v): %s, want %s", name, sudo, line, wantJMX)
				}
			}
			if lines == 0 {
				t.Errorf("%s (sudo=%v): no tool ran:\n%s", name, sudo, out)
			}
		}
	}
}
