package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

func TestPurserImmutableTaxRollbackBoundary(t *testing.T) {
	if !containsPurser(releases.RollbackDisabledFor("v0.3.14-rc4")) {
		t.Error("immutable invoice contract must disable automatic Purser rollback")
	}
	for _, tt := range []struct {
		current, target string
		refused         bool
	}{
		{"v0.3.14-rc4", "v0.3.14-rc3", true},
		{"v0.3.14-rc4", "v0.3.13", true},
		{"v0.3.14", "v0.3.14-rc4", false},
		{"v0.3.14-rc3", "v0.3.13", false},
	} {
		t.Run(tt.current+"_to_"+tt.target, func(t *testing.T) {
			err := sourceFloorRefusal([]runningInstance{{Service: "purser", Host: "billing-1", Version: tt.current}}, tt.target, releases.MinSourceVersionFor)
			if (err != nil) != tt.refused {
				t.Fatalf("refused=%t, want %t: %v", err != nil, tt.refused, err)
			}
		})
	}
	if err := sourceFloorRefusal([]runningInstance{{Service: "purser", Host: "old", Version: "v0.3.14-rc3"}, {Service: "purser", Host: "new", Version: "v0.3.14-rc4"}}, "v0.3.14-rc3", releases.MinSourceVersionFor); err == nil {
		t.Fatal("mixed replicas must protect the newer invoice contract")
	}
}

func TestPurserRollbackFenceRunsWithoutGenericSourceFloors(t *testing.T) {
	restore := stubSourceFloor(t, func() bool { return false }, releases.MinSourceVersionFor, func(context.Context, io.Writer, *ssh.Pool, *inventory.Manifest) ([]runningInstance, error) {
		return []runningInstance{{Service: "purser", Host: "billing", Version: "v0.3.14-rc4"}}, nil
	})
	defer restore()
	if err := enforceSourceFloor(t.Context(), &bytes.Buffer{}, &resolvedCluster{Manifest: &inventory.Manifest{}}, nil, "v0.3.14-rc3"); err == nil {
		t.Fatal("absence of generic floors must not bypass the invoice compatibility boundary")
	}
}

func TestPurserTaxRollbackRefusalReportsFirstBlockingReplica(t *testing.T) {
	const (
		newer      = "[source floor] purser on new runs v0.3.14-rc4 with immutable issued invoices; moving to v0.3.13 is unsupported, recover forward or restore no earlier than v0.3.14-rc4"
		unreadable = `[source floor] cannot verify Purser's immutable invoice contract on unknown from version " dev "; refusing downgrade`
	)
	old := runningInstance{Service: "purser", Host: "old", Version: "v0.3.13"}
	current := runningInstance{Service: "purser", Host: "new", Version: " 0.3.14-rc4-2-gabcdef1 "}
	unknown := runningInstance{Service: "purser", Host: "unknown", Version: " dev "}
	other := runningInstance{Service: "commodore", Host: "core", Version: "v0.3.17"}
	for _, tt := range []struct {
		name, target, want string
		fleet              []runningInstance
	}{
		{"newer replica first", "v0.3.13", newer, []runningInstance{other, old, current, unknown}},
		{"unreadable replica first", "v0.3.13", unreadable, []runningInstance{old, unknown, current}},
		{"other services", "v0.3.13", "", []runningInstance{other, old}},
		{"target at the boundary", "v0.3.14-rc4", "", []runningInstance{current, unknown}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := ""
			if err := purserTaxRollbackRefusal(tt.fleet, tt.target); err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Fatalf("refusal = %q, want %q", got, tt.want)
			}
		})
	}
}

func containsPurser(names []string) bool {
	for _, n := range names {
		if n == "purser" {
			return true
		}
	}
	return false
}
