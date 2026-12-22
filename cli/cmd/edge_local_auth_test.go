package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// The CLI sends the edge's local secret with every mode change, and keeps
// working against a Helmsman that has none.
func TestEdgeModeChangeSendsTheLocalSecret(t *testing.T) {
	type seen struct{ authorization, body string }
	calls := make(chan seen, 1)
	var refuse atomic.Bool
	helmsman := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls <- seen{r.Header.Get("Authorization"), string(raw)}
		if refuse.Load() {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer helmsman.Close()
	// sudo must not reach the machine's own files from a test.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	state := t.TempDir()
	t.Setenv("HELMSMAN_STATE_DIR", state)
	t.Setenv("HOME", t.TempDir())
	run := func(args []string) (seen, error) {
		_, err := newEdgeModeRunner("", "", "native")(context.Background(), args)
		return <-calls, err
	}
	change := []string{"-s", "-f", "-X", "POST", "-H", "Content-Type: application/json", "-d", `{"mode":"draining","reason":"it's \"due\""}`, helmsman.URL + "/node/mode"}

	if got, err := run(change); err != nil || got.authorization != "" {
		t.Fatalf("change on an edge without a secret: err %v, authorization %q; want it sent without one", err, got.authorization)
	}
	refuse.Store(true)
	if _, err := run(change); err == nil || !strings.Contains(err.Error(), "as root") {
		t.Fatalf("refused change without a readable secret = %v, want the way to repair it", err)
	}
	refuse.Store(false)

	if err := os.WriteFile(filepath.Join(state, "local-auth"), []byte("the-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := run(change)
	if err != nil {
		t.Fatal(err)
	}
	if got.authorization != "Bearer the-secret" || got.body != change[7] {
		t.Fatalf("authorization %q, body %q; want the secret and the unchanged body", got.authorization, got.body)
	}
	if read, readErr := run([]string{"-s", "-f", helmsman.URL + "/node/mode"}); readErr != nil || read.authorization != "" {
		t.Fatalf("read: err %v, authorization %q; want no secret on a read", readErr, read.authorization)
	}
	refuse.Store(true)
	_, err = run(change)
	if err == nil || strings.Contains(err.Error(), "the-secret") {
		t.Fatalf("refused change = %v, want an error without the secret", err)
	}
	program, args := edgeManagementCurl(change)
	if strings.Contains(program+strings.Join(args, " "), "the-secret") {
		t.Fatal("the secret is on the command line")
	}
}
