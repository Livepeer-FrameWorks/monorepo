package handlers

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

// The health poller and its gRPC watcher run in the process's worker set and return when it stops, so neither is
// left to write a verdict through the database pool the process closes next.
func TestHealthPollerStopsWithTheWorkerSet(t *testing.T) {
	mockDB, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	Init(mockDB, logging.NewLogger())
	// StartHealthPoller installs the process-wide probe client and refresh bound; later tests expect the defaults.
	previousProbe, previousRefresh := currentHealthProbe.Load(), healthRefreshAfterSeconds.Load()
	t.Cleanup(func() {
		currentHealthProbe.Store(previousProbe)
		healthRefreshAfterSeconds.Store(previousRefresh)
	})

	workers := fwserver.NewWorkers()
	StartHealthPoller(workers, HealthPollerConfig{
		PollIntervalSeconds: 3600, TimeoutMS: 100, GRPCWatch: true, WatchRefreshSeconds: 3600,
	})
	markers := []string{"handlers.StartHealthPoller.func", "handlers.runGrpcHealthWatchers"}
	for deadline := time.Now().Add(5 * time.Second); pollerGoroutines(markers) == ""; {
		if time.Now().After(deadline) {
			t.Fatal("the health poller did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if !workers.Stop(stopCtx) {
		t.Fatalf("the health poller did not return after its context was cancelled:\n%s", pollerGoroutines(markers))
	}
	if leftover := pollerGoroutines(markers); leftover != "" {
		t.Fatalf("the health poller outlived the stopped worker set:\n%s", leftover)
	}
}

// pollerGoroutines returns the stacks of the running goroutines that have a frame matching one of markers.
func pollerGoroutines(markers []string) string {
	buf := make([]byte, 1<<24)
	buf = buf[:runtime.Stack(buf, true)]
	var matched []string
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "TestHealthPollerStopsWithTheWorkerSet") {
			continue
		}
		for _, marker := range markers {
			if strings.Contains(stack, marker) {
				matched = append(matched, stack)
				break
			}
		}
	}
	return strings.Join(matched, "\n\n")
}

// Each health probe of the poller opens its own connection. An instance whose
// advertise host also names a second instance (the second Quartermaster
// replica's alias in the stack) was otherwise judged for good by the address
// the first successful probe reached: the kept-alive connection to the other,
// healthy instance answered every later probe, so the silent instance was
// never marked unhealthy.
func TestHealthPollerProbesOnAFreshConnectionEachTime(t *testing.T) {
	var dialed atomic.Int32
	instance := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	instance.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			dialed.Add(1)
		}
	}
	instance.Start()
	defer instance.Close()

	mockDB, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	Init(mockDB, logging.NewLogger())
	previousProbe, previousRefresh := currentHealthProbe.Load(), healthRefreshAfterSeconds.Load()
	t.Cleanup(func() {
		currentHealthProbe.Store(previousProbe)
		healthRefreshAfterSeconds.Store(previousRefresh)
	})
	workers := fwserver.NewWorkers()
	StartHealthPoller(workers, HealthPollerConfig{PollIntervalSeconds: 3600, TimeoutMS: 2000})
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		workers.Stop(stopCtx)
	})

	host, portText, err := net.SplitHostPort(instance.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	inst := serviceInstance{id: "qm-1", serviceID: "quartermaster", proto: "http", host: host, port: port, path: "/health"}
	probe := currentHealthProbe.Load()
	for round := 1; round <= 3; round++ {
		if err := probe.check(inst, "http"); err != nil {
			t.Fatalf("probe %d: %v", round, err)
		}
	}
	if got := dialed.Load(); got != 3 {
		t.Fatalf("three probes opened %d connections to the instance, want one each", got)
	}
}
