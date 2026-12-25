package config

import (
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func resetBlockedAddresses(t *testing.T) {
	t.Helper()
	previous := blockedAddresses.Load()
	blockedAddresses.Store(nil)
	t.Cleanup(func() { blockedAddresses.Store(previous) })
}

// Mist connects to push targets itself, so the addresses go into the templates
// it checks each connection against, beside the operator's own ranges.
func TestPushTemplatesDenyBlockedAddresses(t *testing.T) {
	resetBlockedAddresses(t)
	appconfigtest.Setenv(t, "HELMSMAN_STATE_DIR", t.TempDir())
	appconfigtest.Setenv(t, "RESTREAM_DENIED_CIDRS", "10.9.0.0/16")
	seed := &ipcpb.ConfigSeed{Templates: []*ipcpb.StreamTemplate{
		{Def: &ipcpb.StreamDef{Name: "live"}}, {Def: &ipcpb.StreamDef{Name: "pull"}},
	}}
	denied := func(name string) any {
		return streamConfigsFromSeed(seed, "http://foghorn:18008", "edge-node-1")[name]["push_denied_cidrs"]
	}
	ApplyBlockedAddresses(&ipcpb.BlockedAddresses{Addresses: []string{
		"2606:4700::7", "::ffff:198.51.100.7", "not-an-address", "198.51.100.7",
	}}, logging.NewLogger())
	for _, name := range []string{"live", "pull"} {
		if got := denied(name); got != "10.9.0.0/16,198.51.100.7,2606:4700::7" {
			t.Errorf("%s push_denied_cidrs = %q", name, got)
		}
	}
	for host, want := range map[string]bool{
		"198.51.100.7": true, "2606:4700::7": true, "198.51.100.8": false, "cdn.example": false, "": false,
	} {
		if got := BlockedAddress(host); got != want {
			t.Errorf("BlockedAddress(%q) = %v, want %v", host, got, want)
		}
	}

	// A restart keeps the list until Foghorn sends another.
	blockedAddresses.Store(nil)
	loadBlockedAddresses(logging.NewLogger())
	if !BlockedAddress("198.51.100.7") {
		t.Error("the list was lost on restart")
	}
	ApplyBlockedAddresses(&ipcpb.BlockedAddresses{}, logging.NewLogger())
	if got := denied("live"); got != "10.9.0.0/16" || BlockedAddress("198.51.100.7") {
		t.Errorf("push_denied_cidrs = %q after an empty list", got)
	}
}
