package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/cli/pkg/credentials"
)

func TestRotateServiceTokenStepsWriteFragmentsWithoutPrintingSecrets(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{credentials.ServiceTokenKey: "old-token"}

	var out bytes.Buffer
	beginPath := filepath.Join(dir, "begin.env")
	if err := writeServiceTokenRotationStep(&out, credentials.ServiceTokenRotationBegin, env, beginPath); err != nil {
		t.Fatal(err)
	}
	begin := readFragment(t, beginPath)
	next := begin[credentials.ServiceTokenAcceptedKey]
	if next == "" || len(begin) != 1 {
		t.Fatalf("begin fragment = %v, want only SERVICE_TOKEN_ACCEPTED", begin)
	}
	if strings.Contains(out.String(), next) || strings.Contains(out.String(), "old-token") {
		t.Fatalf("begin output printed a token:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "sops-env.sh set <shared-secrets-file> SERVICE_TOKEN_ACCEPTED") || !strings.Contains(out.String(), "--stage promote") {
		t.Fatalf("begin output lacks the import command or the next step:\n%s", out.String())
	}
	if err := writeServiceTokenRotationStep(&out, credentials.ServiceTokenRotationBegin, env, beginPath); err == nil {
		t.Fatal("begin overwrote an existing fragment")
	}

	env[credentials.ServiceTokenAcceptedKey] = next
	out.Reset()
	promotePath := filepath.Join(dir, "promote.env")
	if err := writeServiceTokenRotationStep(&out, credentials.ServiceTokenRotationPromote, env, promotePath); err != nil {
		t.Fatal(err)
	}
	promote := readFragment(t, promotePath)
	if promote[credentials.ServiceTokenKey] != next || promote[credentials.ServiceTokenAcceptedKey] != "old-token" {
		t.Fatalf("promote fragment = %v", promote)
	}
	if !strings.Contains(out.String(), "--stage finish") {
		t.Fatalf("promote output lacks the next step:\n%s", out.String())
	}

	env[credentials.ServiceTokenKey], env[credentials.ServiceTokenAcceptedKey] = next, "old-token"
	out.Reset()
	if err := writeServiceTokenRotationStep(&out, credentials.ServiceTokenRotationFinish, env, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "sops-env.sh delete <shared-secrets-file> SERVICE_TOKEN_ACCEPTED") {
		t.Fatalf("finish output lacks the delete command:\n%s", out.String())
	}
}

func readFragment(t *testing.T, path string) map[string]string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %o, want 600", path, info.Mode().Perm())
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(payload), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			values[key] = value
		}
	}
	return values
}
