package database

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestCapabilityCatalogServices(t *testing.T) {
	want := []string{
		"bosun",
		"commodore",
		"foghorn",
		"lookout",
		"navigator",
		"network-observer",
		"periscope-ingest",
		"periscope-metering",
		"periscope-query",
		"purser",
		"quartermaster",
		"skipper",
	}
	if got := CapabilityServices(); !reflect.DeepEqual(got, want) {
		t.Fatalf("CapabilityServices() = %v, want %v", got, want)
	}
	for _, service := range want {
		if got := len(capabilityCatalog[service]); got == 0 {
			t.Errorf("%s has no capability probes", service)
		}
	}
}

func TestCapabilitiesForReturnsCopyForEngine(t *testing.T) {
	postgres := CapabilitiesFor("periscope-metering", EnginePostgres)
	clickhouse := CapabilitiesFor("periscope-metering", EngineClickHouse)
	if len(postgres) != 2 || len(clickhouse) != 3 {
		t.Fatalf("periscope-metering capabilities = postgres:%d clickhouse:%d, want 2 and 3", len(postgres), len(clickhouse))
	}
	originalProbe := postgres[0].Probe
	postgres[0].Probe = "broken"
	if CapabilitiesFor("periscope-metering", EnginePostgres)[0].Probe != originalProbe {
		t.Fatal("CapabilitiesFor returned catalog storage instead of a copy")
	}
}

func TestPeriscopeIngestDeclaresBothRuntimeStores(t *testing.T) {
	if got := len(CapabilitiesFor("periscope-ingest", EnginePostgres)); got != 1 {
		t.Fatalf("periscope-ingest PostgreSQL capabilities = %d, want 1", got)
	}
	if got := len(CapabilitiesFor("periscope-ingest", EngineClickHouse)); got != 7 {
		t.Fatalf("periscope-ingest ClickHouse capabilities = %d, want 7", got)
	}
}

func TestNavigatorCapabilitiesCoverAliasWorkQueues(t *testing.T) {
	capabilities := CapabilitiesFor("navigator", EnginePostgres)
	if len(capabilities) != 3 {
		t.Fatalf("Navigator capabilities = %d, want edge state, retirement queue and order retries", len(capabilities))
	}
	if capabilities[0].Name != "tenant edge apply state" || capabilities[1].Name != "tenant alias retirement queue" || capabilities[2].Name != "certificate order retries" {
		t.Fatalf("Navigator capability names = %q, %q, %q", capabilities[0].Name, capabilities[1].Name, capabilities[2].Name)
	}
}

func TestVerifyCapabilitiesIdentifiesFailedRequirement(t *testing.T) {
	sentinel := errors.New("undefined column")
	queries := 0
	err := VerifyCapabilities(context.Background(), "purser", EnginePostgres, func(_ context.Context, query string) error {
		queries++
		if queries == 2 {
			return sentinel
		}
		if query == "" {
			t.Fatal("empty capability probe")
		}
		return nil
	})
	var capabilityErr *CapabilityError
	if !errors.As(err, &capabilityErr) {
		t.Fatalf("VerifyCapabilities() error = %T %v, want *CapabilityError", err, err)
	}
	if capabilityErr.Service != "purser" || capabilityErr.Engine != EnginePostgres || capabilityErr.Capability != "provider webhook leasing" {
		t.Fatalf("capability error = %+v", capabilityErr)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("capability error does not unwrap original error: %v", err)
	}
	if queries != 2 {
		t.Fatalf("executed %d probes after failure, want 2", queries)
	}
}

func TestVerifyPostgresCapabilitiesChecksEveryProbeInOneStatement(t *testing.T) {
	var queries []string
	err := VerifyPostgresCapabilities(context.Background(), "foghorn", func(_ context.Context, query string) error {
		queries = append(queries, query)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 {
		t.Fatalf("executed %d statements, want one for every capability", len(queries))
	}
	for i, capability := range CapabilitiesFor("foghorn", EnginePostgres) {
		branch := fmt.Sprintf("(SELECT count(*) FROM (%s) AS capability_%d)", capability.Probe, i)
		if !strings.Contains(queries[0], branch) {
			t.Fatalf("combined probe does not execute capability %q as %s", capability.Name, branch)
		}
	}
}

// The combined PostgreSQL check executes every probe, so a probe may only read
// nothing (LIMIT 0) or be a declared executing probe that names no relation.
func TestEveryCapabilityProbeReadsNoRows(t *testing.T) {
	limitZero := regexp.MustCompile(`(?i)\bLIMIT\s+0\s*$`)
	readsRelation := regexp.MustCompile(`(?i)\b(FROM|JOIN)\b`)
	for _, service := range CapabilityServices() {
		for _, capability := range capabilityCatalog[service] {
			probe := strings.TrimSpace(capability.Probe)
			switch {
			case capability.Executes:
				if readsRelation.MatchString(probe) {
					t.Errorf("%s executing capability %q reads a relation: %s", service, capability.Name, probe)
				}
			case !limitZero.MatchString(probe):
				t.Errorf("%s capability %q neither ends in LIMIT 0 nor is marked Executes: %s", service, capability.Name, probe)
			}
		}
	}
}

func TestVerifyPostgresCapabilitiesNamesTheFailedRequirement(t *testing.T) {
	sentinel := errors.New("undefined column")
	failing := CapabilitiesFor("foghorn", EnginePostgres)[2]
	err := VerifyPostgresCapabilities(context.Background(), "foghorn", func(_ context.Context, query string) error {
		if strings.Contains(query, failing.Probe) {
			return sentinel
		}
		return nil
	})
	var capabilityErr *CapabilityError
	if !errors.As(err, &capabilityErr) || capabilityErr.Capability != failing.Name || !errors.Is(err, sentinel) {
		t.Fatalf("VerifyPostgresCapabilities() error = %v, want capability %q wrapping the engine error", err, failing.Name)
	}
}

func TestVerifyPostgresCapabilitiesStopsWhenItsContextEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	queries := 0
	err := VerifyPostgresCapabilities(ctx, "foghorn", func(ctx context.Context, _ string) error {
		queries++
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || queries != 1 {
		t.Fatalf("error = %v after %d statements, want context.Canceled after one", err, queries)
	}
}
