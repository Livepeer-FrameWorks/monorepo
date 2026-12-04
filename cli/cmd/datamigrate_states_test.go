package cmd

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"frameworks/cli/pkg/provisioner"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
)

// countingStateSource answers every state as status and counts the reads of
// each migration.
type countingStateSource struct {
	mu     sync.Mutex
	reads  map[string]int
	status map[string]datamigrate.Status
}

func (c *countingStateSource) source(ctx context.Context, service, id string) datamigrate.LiveStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reads == nil {
		c.reads = map[string]int{}
	}
	c.reads[service+"/"+id]++
	return datamigrate.LiveStatus{ID: id, Service: service, Status: c.status[service+"/"+id]}
}

func (c *countingStateSource) n(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[key]
}

// Each state costs several SSH calls. The gate's states are read at once, and
// the gate then walks them in order from what was read.
func TestReadAheadDataMigrationsReadsTheStatesAtOnce(t *testing.T) {
	reqs := []datamigrate.Requirement{
		{Service: "commodore", ID: "a"}, {Service: "commodore", ID: "b"}, {Service: "purser", ID: "c"}, {Service: "purser", ID: "c"},
	}
	var (
		mu      sync.Mutex
		waiting int
		all     = make(chan struct{})
		late    bool
	)
	src := func(_ context.Context, service, id string) datamigrate.LiveStatus {
		mu.Lock()
		waiting++
		if waiting == 3 {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(2 * time.Second):
			mu.Lock()
			late = true
			mu.Unlock()
		}
		return datamigrate.LiveStatus{ID: id, Service: service, Status: datamigrate.StatusCompleted}
	}
	ahead := readAheadDataMigrations(context.Background(), src, reqs)
	if late {
		t.Fatal("the states were read one at a time")
	}
	if waiting != 3 {
		t.Fatalf("%d states read for 3 distinct migrations", waiting)
	}
	for _, r := range reqs {
		if live := ahead(context.Background(), r.Service, r.ID); live.Status != datamigrate.StatusCompleted || live.ID != r.ID {
			t.Fatalf("%s/%s answered %+v, want its own completed state", r.Service, r.ID, live)
		}
	}
	if waiting != 3 {
		t.Fatalf("the gate's reads went to the source again: %d reads", waiting)
	}
	// A state nobody read ahead is read through the source.
	counting := &countingStateSource{status: map[string]datamigrate.Status{"foghorn/z": datamigrate.StatusPending}}
	ahead = readAheadDataMigrations(context.Background(), counting.source, nil)
	if live := ahead(context.Background(), "foghorn", "z"); live.Status != datamigrate.StatusPending || counting.n("foghorn/z") != 1 {
		t.Fatalf("unread state = %+v after %d read(s), want pending from one read", live, counting.n("foghorn/z"))
	}
}

// A release reads the prior data migrations in its preflight and in the gate
// of every service. A migration read as completed stays completed, so it is
// read once per command; one that is not completed is read every time.
func TestCompletedDataMigrationIsReadOncePerCommand(t *testing.T) {
	counting := &countingStateSource{status: map[string]datamigrate.Status{
		"commodore/done":    datamigrate.StatusCompleted,
		"commodore/pending": datamigrate.StatusPending,
	}}
	ctx := withConvergeSurvey(context.Background(), newConvergeSurvey())
	for range 3 {
		src := rememberCompletedDataMigrations(ctx, counting.source)
		if live := src(ctx, "commodore", "done"); live.Status != datamigrate.StatusCompleted {
			t.Fatalf("done = %+v", live)
		}
		if live := src(ctx, "commodore", "pending"); live.Status != datamigrate.StatusPending {
			t.Fatalf("pending = %+v", live)
		}
	}
	if got := counting.n("commodore/done"); got != 1 {
		t.Errorf("completed migration read %d times by 3 gates, want 1", got)
	}
	if got := counting.n("commodore/pending"); got != 3 {
		t.Errorf("pending migration read %d times by 3 gates, want 3", got)
	}

	// Without a survey every gate reads for itself.
	src := rememberCompletedDataMigrations(context.Background(), counting.source)
	src(context.Background(), "commodore", "done")
	if got := counting.n("commodore/done"); got != 2 {
		t.Errorf("a command without a survey must read the state: %d reads", got)
	}
}

// A migration's state is read through the installed binary of the service
// that registers it, and an upgraded binary can register it differently. A
// completed state is therefore remembered only until this command changes
// something.
func TestCompletedDataMigrationIsReadAgainAfterAChange(t *testing.T) {
	counting := &countingStateSource{status: map[string]datamigrate.Status{"periscope-metering/attribution": datamigrate.StatusCompleted}}
	ctx := withConvergeSurvey(context.Background(), newConvergeSurvey())
	src := rememberCompletedDataMigrations(ctx, counting.source)
	src(ctx, "periscope-metering", "attribution")
	src(ctx, "periscope-metering", "attribution")
	if got := counting.n("periscope-metering/attribution"); got != 1 {
		t.Fatalf("read %d times with nothing changed in between, want 1", got)
	}
	provisioner.RecordMutation("core-1", "periscope-metering")
	src(ctx, "periscope-metering", "attribution")
	if got := counting.n("periscope-metering/attribution"); got != 2 {
		t.Fatalf("read %d times, want the state read again after its service was changed", got)
	}
}

// A state that could not be read is never remembered as completed.
func TestUnreadableDataMigrationIsNotRemembered(t *testing.T) {
	reads := 0
	src := func(_ context.Context, service, id string) datamigrate.LiveStatus {
		reads++
		return datamigrate.LiveStatus{ID: id, Service: service, Status: datamigrate.StatusCompleted, FetchError: errors.New("ssh: connection reset")}
	}
	ctx := withConvergeSurvey(context.Background(), newConvergeSurvey())
	for range 2 {
		if live := rememberCompletedDataMigrations(ctx, src)(ctx, "commodore", "a"); live.FetchError == nil {
			t.Fatalf("read = %+v, want the fetch error", live)
		}
	}
	if reads != 2 {
		t.Fatalf("unreadable state read %d times by 2 gates, want 2", reads)
	}
}
