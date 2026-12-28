//go:build schema_verify

package jobs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// An object store that does not answer the manifest request of one upload must not keep the other queued jobs from
// being dispatched, and no job of the pass may stay claimed without having been handled: a claimed job is only
// looked at again after minutes, as a failed attempt.
func TestDispatchPassHandlesEveryClaimedJobBesideASlowSource_RealPG(t *testing.T) {
	const jobs = 20
	conn := useDistantDatabase(t, 120*time.Millisecond)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	useRuntimeProcessingInventory(t)
	oldAccess := clusterAccessibleForTenant
	clusterAccessibleForTenant = func(context.Context, string, string) bool { return true }
	t.Cleanup(func() { clusterAccessibleForTenant = oldAccess })
	t.Cleanup(control.SetupTestRegistry("", nil))
	touchInCluster(sm, "pass-edge", routeTestCluster)
	setNodeMemory(sm, "pass-edge", 4<<30, map[string]state.ClassCapacity{mist.ProcessingClassVideoTranscode: {Total: 64}})

	silent := make(chan struct{})
	store := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-silent:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(store.Close)
	t.Cleanup(func() { close(silent) })
	for i := range jobs {
		hash, source := fmt.Sprintf("passupload%022d", i), "s3://bucket/upload.mp4"
		if i == 0 {
			source = "s3://bucket/upload/index.m3u8"
		}
		if _, err := conn.Exec(`INSERT INTO foghorn.artifacts(artifact_hash,tenant_id,artifact_type,status,origin_cluster_id,s3_url,durable_backend_local) VALUES($1,$2::uuid,'vod','queued',$3,$4,true)`, hash, admissionJobTenant, routeTestCluster, source); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(`INSERT INTO foghorn.processing_jobs(job_id,tenant_id,artifact_hash,job_type,status,source_url,created_at) VALUES(gen_random_uuid(),$1::uuid,$2,'transcode','queued',$3,(NOW() AT TIME ZONE 'UTC')-INTERVAL '1 minute'+($4::int*INTERVAL '1 second'))`, admissionJobTenant, hash, store.URL, i); err != nil {
			t.Fatal(err)
		}
	}

	dispatcher := NewProcessingDispatcher(ProcessingDispatcherConfig{DB: control.GetDB(), Logger: logging.NewLogger()})
	started := time.Now()
	dispatcher.dispatch()
	elapsed := time.Since(started)

	var claimed, handled, retries int
	if err := conn.QueryRow(`SELECT count(*) FILTER (WHERE status = 'dispatched'), count(*) FILTER (WHERE status = 'queued' AND next_attempt_at IS NOT NULL), sum(retry_count) FROM foghorn.processing_jobs`).Scan(&claimed, &handled, &retries); err != nil {
		t.Fatal(err)
	}
	if claimed != 0 || handled != jobs || retries != 0 {
		t.Fatalf("a pass of %s left %d jobs claimed and handled %d with %d retries counted, want 0, %d and 0", elapsed, claimed, handled, retries, jobs)
	}
	if elapsed > 20*time.Second {
		t.Fatalf("the pass took %s", elapsed)
	}
	t.Logf("handled %d jobs in %s", handled, elapsed.Round(time.Millisecond))
}
