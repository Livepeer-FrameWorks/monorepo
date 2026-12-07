package cmd

import (
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	pkgdatabase "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

func settingsDoctorManifest() *inventory.Manifest {
	return &inventory.Manifest{Services: map[string]inventory.ServiceConfig{
		"foghorn-eu":    {Enabled: true, Deploy: "foghorn", Hosts: []string{"regional-eu-1", "regional-eu-2", "regional-eu-3"}},
		"foghorn-us":    {Enabled: true, Deploy: "foghorn", Hosts: []string{"regional-us-1", "regional-us-2"}},
		"commodore":     {Enabled: true, Host: "central-eu-1"},
		"quartermaster": {Enabled: true, Host: "central-eu-1"},
		"bridge":        {Enabled: true, Host: "central-eu-1"},
		"foghorn-old":   {Enabled: false, Deploy: "foghorn", Hosts: []string{"old-1"}},
		"purser-side":   {Enabled: true, Deploy: "purser", Host: "central-eu-1", DatabaseDeployment: "billing"},
	}}
}

// Every enabled process of a database-backed service on the primary deployment opens up to one full pool.
func TestYugabyteConnectionDemandCountsDatabaseServiceReplicas(t *testing.T) {
	pool := pkgdatabase.DefaultConfig().MaxOpenConns
	demand := yugabyteConnectionDemand(settingsDoctorManifest())
	got := map[string]int{}
	total := 0
	for _, d := range demand {
		got[d.Service] = d.Replicas
		if d.Connections != d.Replicas*pool {
			t.Fatalf("%s connections = %d, want replicas times the pool size %d", d.Service, d.Connections, pool)
		}
		total += d.Connections
	}
	want := map[string]int{"foghorn-eu": 3, "foghorn-us": 2, "commodore": 1, "quartermaster": 1}
	if len(got) != len(want) {
		t.Fatalf("demand = %+v, want %v (no bridge, disabled entries or other deployments)", got, want)
	}
	for service, replicas := range want {
		if got[service] != replicas {
			t.Fatalf("%s replicas = %d, want %d", service, got[service], replicas)
		}
	}
	if total != 7*pool {
		t.Fatalf("total = %d, want %d", total, 7*pool)
	}
}

func TestSummarizeYugabyteSettings(t *testing.T) {
	demand := []yugabyteServiceConnections{{Service: "foghorn-eu", Replicas: 3, Connections: 75}, {Service: "commodore", Replicas: 1, Connections: 25}}
	rc := func(host string, max int) yugabyteTserverSettings {
		return yugabyteTserverSettings{Host: host, MaxConnections: max, DefaultIsolation: "read committed", EffectiveIsolation: "read committed"}
	}

	healthy := summarizeYugabyteSettings([]yugabyteTserverSettings{rc("yuga-1", 300), rc("yuga-2", 300), rc("yuga-3", 300)}, demand)
	if !healthy.OK || healthy.Status != "healthy" || !strings.Contains(healthy.Message, "100 connections from 4 service processes") || !strings.Contains(healthy.Message, "read committed") {
		t.Fatalf("roomy cluster = %+v", healthy)
	}
	if healthy.Metadata["yuga-1"] != "max_connections=300 isolation=read committed" || healthy.Metadata["demand.foghorn-eu"] != "3 x 25 = 75" {
		t.Fatalf("metadata = %v", healthy.Metadata)
	}

	// Balanced, 100 fit in 3 x 40 = 120, but the 2 tservers left after one fails hold only 80.
	tight := summarizeYugabyteSettings([]yugabyteTserverSettings{rc("yuga-1", 40), rc("yuga-2", 40), rc("yuga-3", 40)}, demand)
	if tight.OK || tight.Status != yugabyteLayoutWarning || !strings.Contains(tight.Error, "one tserver") {
		t.Fatalf("no failover headroom = %+v, want a warning", tight)
	}

	full := summarizeYugabyteSettings([]yugabyteTserverSettings{rc("yuga-1", 30), rc("yuga-2", 30), rc("yuga-3", 30)}, demand)
	if full.OK || full.Status != "unhealthy" || !strings.Contains(full.Error, "100 connections") || !strings.Contains(full.Error, "90") {
		t.Fatalf("demand above capacity = %+v, want unhealthy", full)
	}

	off := rc("yuga-2", 300)
	off.EffectiveIsolation = "repeatable read"
	noRC := summarizeYugabyteSettings([]yugabyteTserverSettings{rc("yuga-1", 300), off, rc("yuga-3", 300)}, demand)
	if noRC.OK || noRC.Status != "unhealthy" || !strings.Contains(noRC.Error, "read committed is off on yuga-2") {
		t.Fatalf("read committed off = %+v, want unhealthy naming the tserver", noRC)
	}

	if step := doctorServiceRemediation("Yugabyte settings"); !strings.Contains(step.Cmd, "provision --only infrastructure") {
		t.Fatalf("settings remediation = %+v, want the infrastructure provision that renders tserver flags", step)
	}

	unread := yugabyteTserverSettings{Host: "yuga-3", Err: "ssh connect yuga-3: refused"}
	partial := summarizeYugabyteSettings([]yugabyteTserverSettings{rc("yuga-1", 300), rc("yuga-2", 300), unread}, demand)
	if partial.OK || partial.Status != "degraded" || !strings.Contains(partial.Error, "yuga-3: ssh connect yuga-3: refused") {
		t.Fatalf("unreadable tserver = %+v, want degraded", partial)
	}
}
