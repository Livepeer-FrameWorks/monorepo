package handlers

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// The partition tests tell hosts apart by their advertise host. The poller's
// own host serves HTTP on 127.0.0.1; "localhost" reaches the same server as
// a second reachable host. The IPv6 literals stand for hosts the poller
// cannot reach: written without brackets they fail to dial at once.
const (
	unreachableHostA = "::1"
	unreachableHostB = "0:0:0:0:0:0:0:1"
	unreachableHostC = "0::1"
)

type partitionRound struct {
	t      *testing.T
	mock   sqlmock.Sqlmock
	rows   *sqlmock.Rows
	port   int
	closed func()
}

func newPartitionRound(t *testing.T) *partitionRound {
	t.Helper()
	mockDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	mock.MatchExpectationsInOrder(false)
	Init(mockDB, logging.NewLogger())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/down" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	_, portText, _ := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	port, _ := strconv.Atoi(portText)
	r := &partitionRound{
		t: t, mock: mock, port: port,
		rows: sqlmock.NewRows([]string{
			"instance_id", "service_id", "cluster_id", "protocol", "advertise_host", "port",
			"path", "last_health_check", "default_protocol", "assigned_cluster_id", "assigned_base_url", "health_status",
		}),
	}
	r.closed = func() {
		server.Close()
		_ = mockDB.Close()
	}
	t.Cleanup(r.closed)
	return r
}

// instance lists an instance on host whose stored status is previous; the
// round writes want for it.
func (r *partitionRound) instance(id, host, previous, want string) {
	r.rows.AddRow(id, "bridge", "core-eu-1", "http", host, r.port, "/health", time.Now().Add(-time.Minute), "http", "", "", previous)
	r.mock.ExpectQuery(`UPDATE quartermaster\.service_instances`).
		WithArgs(id, want, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"old_status", "service_id"}).AddRow(previous, "bridge"))
}

func (r *partitionRound) run() pollRound {
	r.t.Helper()
	r.mock.ExpectQuery(`SELECT si\.instance_id, si\.service_id`).WillReturnRows(r.rows)
	round, err := pollOnce(&http.Client{Timeout: time.Second}, make(chan struct{}, 4), 10, 0, newProbeSchedule(), func(string) HealthWatchTLS { return HealthWatchTLS{} })
	if err != nil {
		r.t.Fatalf("pollOnce: %v", err)
	}
	if err := r.mock.ExpectationsWereMet(); err != nil {
		r.t.Fatalf("round writes: %v", err)
	}
	return round
}

// Production 2026-12-13: a regional server reached the database nodes of its
// datacentre but nothing else. Holding the poller election, it would see every
// instance off its own host fail and mark them all unhealthy, and Navigator
// would drop the whole region from DNS. A round in which no host but one
// answers and instances on two or more other hosts would turn unhealthy is
// what a cut-off poller sees: those instances keep their healthy status (the
// write refreshes it for the DNS freshness gate), the round reports the
// suppression, an instance already unhealthy stays unhealthy, and the reachable
// host's own verdicts are recorded.
func TestPollRoundCutOffFromOtherHostsHoldsTheirHealthyStatus(t *testing.T) {
	r := newPartitionRound(t)
	r.instance("local", "127.0.0.1", "healthy", "healthy")
	r.instance("remote-a", unreachableHostA, "healthy", "healthy")
	r.instance("remote-b", unreachableHostB, "healthy", "healthy")
	r.instance("remote-c", unreachableHostC, "unhealthy", "unhealthy")

	round := r.run()
	if !round.suppressed || round.held != 2 {
		t.Fatalf("round = %+v; want a suppressed round holding 2 verdicts", round)
	}
}

// One host failing is a fault of that host, not of the poller, even when it
// is the only other host: its instances are marked unhealthy.
func TestPollRoundMarksASingleFailedHostUnhealthy(t *testing.T) {
	r := newPartitionRound(t)
	r.instance("local", "127.0.0.1", "healthy", "healthy")
	r.instance("remote-a", unreachableHostA, "healthy", "unhealthy")

	if round := r.run(); round.suppressed || round.held != 0 {
		t.Fatalf("round = %+v; want the failure recorded", round)
	}
}

// A poller that reaches a second host has a network path off its own host, so
// instances on several other hosts failing together is a real outage, such as
// a whole region going down: they are marked unhealthy.
func TestPollRoundWithASecondReachableHostMarksAnOutageUnhealthy(t *testing.T) {
	r := newPartitionRound(t)
	r.instance("local", "127.0.0.1", "healthy", "healthy")
	r.instance("peer", "localhost", "healthy", "healthy")
	r.instance("region-a", unreachableHostA, "healthy", "unhealthy")
	r.instance("region-b", unreachableHostB, "healthy", "unhealthy")

	if round := r.run(); round.suppressed || round.held != 0 {
		t.Fatalf("round = %+v; want the outage recorded", round)
	}
}

// When nothing answers, not even the poller's own host, instances on two or
// more hosts turning unhealthy at once is held as well.
func TestPollRoundInWhichNothingAnswersHoldsHealthyStatus(t *testing.T) {
	r := newPartitionRound(t)
	r.instance("remote-a", unreachableHostA, "healthy", "healthy")
	r.instance("remote-b", unreachableHostB, "healthy", "healthy")

	if round := r.run(); !round.suppressed || round.held != 2 {
		t.Fatalf("round = %+v; want a suppressed round holding 2 verdicts", round)
	}
}

// Failures on the one host that still answers are seen over the shortest path
// the poller has, so they are recorded even in a suppressed round.
func TestSuppressedRoundRecordsFailuresOnTheReachableHost(t *testing.T) {
	r := newPartitionRound(t)
	r.instance("local", "127.0.0.1", "healthy", "healthy")
	r.rows.AddRow("local-down", "bridge", "core-eu-1", "http", "127.0.0.1", r.port, "/down", time.Now(), "http", "", "", "healthy")
	r.instance("remote-a", unreachableHostA, "healthy", "healthy")
	r.instance("remote-b", unreachableHostB, "healthy", "healthy")
	r.mock.ExpectQuery(`UPDATE quartermaster\.service_instances`).
		WithArgs("local-down", "unhealthy", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"old_status", "service_id"}).AddRow("healthy", "bridge"))

	if round := r.run(); !round.suppressed || round.held != 2 {
		t.Fatalf("round = %+v; want a suppressed round holding the 2 remote verdicts", round)
	}
}

// A poller whose round looked cut off gives the election up and does not ask
// for it again for the stand-down period, so a peer with a working network
// takes the poller over. With no peer to take it, it leads again afterwards.
func TestPollerStandsDownAfterASuppressedRound(t *testing.T) {
	Init(nil, logging.NewLogger())
	now := time.Unix(1_700_000_000, 0)
	election := &scriptedElection{answers: []bool{true}}
	p := &pollerLeadership{lock: election, now: func() time.Time { return now }}
	if !p.lead() {
		t.Fatal("did not lead")
	}
	p.standDown(time.Minute)
	if election.released != 1 {
		t.Fatalf("released %d times; want the election given up once", election.released)
	}
	asked := election.asked
	now = now.Add(59 * time.Second)
	if p.lead() {
		t.Fatal("led while standing down")
	}
	if election.asked != asked {
		t.Fatal("asked for the election while standing down")
	}
	now = now.Add(time.Second)
	if !p.lead() {
		t.Fatal("did not take the free election back after standing down")
	}
}
