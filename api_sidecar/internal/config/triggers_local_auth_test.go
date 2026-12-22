package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/localauth"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Mist's URLs of an older Helmsman count as drift, and every managed trigger
// gets the token in a URL that Mist keeps whole.
func TestTriggerURLsWithoutTheLocalTokenAreReplaced(t *testing.T) {
	older := desiredTriggers()
	dir := t.TempDir()
	auth, err := localauth.Load(dir, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	SetLocalAuth(auth)
	t.Cleanup(func() { localAuth = nil })
	record := filepath.Join(dir, "local-auth.mist-confirmed")
	if writeErr := os.WriteFile(record, []byte("from before a rollback"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}

	mist := &recordingMistAPI{backupResult: map[string]any{"config": map[string]any{"triggers": older}}}
	m := &Manager{mistClient: mist, logger: logging.NewLogger()}
	m.repairTriggerDefinitions()
	if len(mist.updatedConfigs) != 1 {
		t.Fatalf("updates = %d, want one", len(mist.updatedConfigs))
	}
	if _, statErr := os.Stat(record); !os.IsNotExist(statErr) {
		t.Errorf("the record that Mist uses the token is still there: %v", statErr)
	}
	written, ok := normalizeTriggerConfig(mist.updatedConfigs[0]["triggers"])
	if !ok || len(written) != 19 {
		t.Fatalf("written triggers = %v", written)
	}
	for name, entries := range written {
		if handler := entries[0].Handler; !strings.Contains(handler, "?k=") || len(handler) > mistTriggerStringLimit {
			t.Errorf("%s handler has %d bytes and token %t", name, len(handler), strings.Contains(handler, "?k="))
		}
	}
}
