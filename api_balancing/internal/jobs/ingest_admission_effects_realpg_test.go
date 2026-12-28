//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/latencyproxy"
	"github.com/google/uuid"
)

const admissionJobTenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

// useDistantDatabase makes control's foreground pool reach a real PostgreSQL through a proxy that adds rtt to every
// round trip, with the production pool size and driver, and returns a direct connection for fixtures.
func useDistantDatabase(t *testing.T, rtt time.Duration) *sql.DB {
	t.Helper()
	direct, dsn := startRealPGForCleanupWithDSN(t)
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := address.Query()
	query.Set("sslmode", "disable")
	address.RawQuery = query.Encode()
	proxy, err := latencyproxy.Start(context.Background(), address.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	address.Host = proxy.Address()
	cfg, _, _ := database.BulkheadConfigs()
	cfg.URL = address.String()
	distant, err := database.Connect(cfg, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = distant.Close() })
	proxy.SetRoundTrip(rtt)
	previous := control.GetDB()
	control.SetDB(distant)
	t.Cleanup(func() { control.SetDB(previous) })
	return direct
}

// seedOwedAdmission records a live publisher whose admission still owes its Decklog event.
func seedOwedAdmission(t *testing.T, conn *sql.DB, stream string, pid int) string {
	t.Helper()
	generation := uuid.NewString()
	if _, err := conn.ExecContext(context.Background(), `
		INSERT INTO foghorn.ingest_sessions
			(id, tenant_id, node_id, stream_internal_name, connector_pid, start_trigger_uuid, started_at_unix_millis, projection_state)
		VALUES ($1::uuid, $2::uuid, 'node-a', $3, $4, $5, 1000, 'active')
		ON CONFLICT DO NOTHING`, generation, admissionJobTenant, stream, pid, generation); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), `
		INSERT INTO foghorn.ingest_admission_effects
			(tenant_id, stream_internal_name, node_id, source_generation, source_revision, decklog_trigger,
			 drain_done, activation_done, broadcast_done)
		VALUES ($1::uuid, $2, 'node-a', $3::uuid, 1, 'event', TRUE, TRUE, TRUE)`,
		admissionJobTenant, stream, generation); err != nil {
		t.Fatalf("seed admission effect: %v", err)
	}
	return generation
}

// Many publishers admitted at once (an edge or a Foghorn replica came back) each owe an effect that starts their
// restreams. With the database far away, every one of them is dispatched within seconds.
func TestAdmissionEffectsOfManyPublishersStartTogether_RealPG(t *testing.T) {
	const publishers = 40
	const deadline = 10 * time.Second
	conn := useDistantDatabase(t, 120*time.Millisecond)
	for i := range publishers {
		seedOwedAdmission(t, conn, fmt.Sprintf("live+restart-%d", i), 1000+i)
	}

	var mu sync.Mutex
	dispatched := map[string]time.Duration{}
	started := time.Now()
	job := NewIngestAdmissionEffectsJob(IngestAdmissionEffectsConfig{
		Logger:   logging.NewLogger(),
		Interval: 100 * time.Millisecond,
		Apply: func(_ context.Context, e control.AdmissionEffect) (control.AdmissionEffectLegResults, error) {
			mu.Lock()
			defer mu.Unlock()
			if _, again := dispatched[e.InternalName]; again {
				t.Errorf("effect of %s dispatched twice", e.InternalName)
			}
			dispatched[e.InternalName] = time.Since(started)
			return control.AdmissionEffectLegResults{DecklogDone: true}, nil
		},
	})
	job.Start()
	defer job.Stop()
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(dispatched) }
	for count() < publishers && time.Since(started) < deadline {
		time.Sleep(20 * time.Millisecond)
	}
	if got := count(); got != publishers {
		t.Fatalf("%d of %d publishers had their restreams dispatched within %s", got, publishers, deadline)
	}
	t.Logf("%d publishers dispatched in %s", publishers, time.Since(started).Round(time.Millisecond))
}

// A slow effect holds up only its own stream: effects of one stream run one after another in the order they were
// admitted, and other streams, including ones admitted while the slow effect runs, do not wait for it.
func TestAdmissionEffectsKeepOrderPerStream_RealPG(t *testing.T) {
	conn := useDistantDatabase(t, 0)
	first := seedOwedAdmission(t, conn, "live+slow", 1)
	second := seedOwedAdmission(t, conn, "live+slow", 2)

	var mu sync.Mutex
	var order []string
	overlapped := false
	running := map[string]bool{}
	release, slowStarted, otherDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	job := NewIngestAdmissionEffectsJob(IngestAdmissionEffectsConfig{
		Logger:   logging.NewLogger(),
		Interval: 20 * time.Millisecond,
		Apply: func(_ context.Context, e control.AdmissionEffect) (control.AdmissionEffectLegResults, error) {
			mu.Lock()
			overlapped = overlapped || running[e.InternalName]
			running[e.InternalName] = true
			order = append(order, e.SourceGeneration)
			mu.Unlock()
			switch {
			case e.SourceGeneration == first:
				close(slowStarted)
				<-release
			case e.InternalName == "live+other":
				close(otherDone)
			}
			mu.Lock()
			running[e.InternalName] = false
			mu.Unlock()
			return control.AdmissionEffectLegResults{DecklogDone: true}, nil
		},
	})
	job.Start()
	defer job.Stop()
	<-slowStarted
	third := seedOwedAdmission(t, conn, "live+slow", 3)
	seedOwedAdmission(t, conn, "live+other", 4)
	select {
	case <-otherDone:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("another stream's effect waited for the slow one")
	}
	time.Sleep(100 * time.Millisecond)
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var pending int
		if err := conn.QueryRowContext(context.Background(), `SELECT count(*) FROM foghorn.ingest_admission_effects WHERE state = 'pending'`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d effects still pending", pending)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	var slow []string
	for _, generation := range order {
		if generation == first || generation == second || generation == third {
			slow = append(slow, generation)
		}
	}
	if overlapped || len(slow) != 3 || slow[0] != first || slow[1] != second || slow[2] != third {
		t.Fatalf("effects of one stream ran as %v (overlapped=%v), want %v in turn", slow, overlapped, []string{first, second, third})
	}
}

// A replica that stops hands its unfinished effects back at once, so a sibling starts those restreams without waiting
// for the lease to run out.
func TestStoppingReplicaHandsBackAdmissionEffects_RealPG(t *testing.T) {
	conn := useDistantDatabase(t, 0)
	seedOwedAdmission(t, conn, "live+handover", 1)
	entered := make(chan struct{})
	job := NewIngestAdmissionEffectsJob(IngestAdmissionEffectsConfig{
		Logger: logging.NewLogger(),
		Apply: func(ctx context.Context, _ control.AdmissionEffect) (control.AdmissionEffectLegResults, error) {
			close(entered)
			<-ctx.Done()
			return control.AdmissionEffectLegResults{}, ctx.Err()
		},
	})
	job.Start()
	<-entered
	job.Stop()
	claimed, err := control.ClaimAdmissionEffects(context.Background(), 10, time.Minute, "sibling")
	if err != nil || len(claimed) != 1 {
		t.Fatalf("a sibling claimed %d effects after the replica stopped (err=%v), want 1", len(claimed), err)
	}
}
