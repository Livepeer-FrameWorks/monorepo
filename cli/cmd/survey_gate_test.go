package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

// A release evaluates the same read-only gate once per service it upgrades.
// What such a gate requires only becomes more true while the release runs, so
// a gate that passed is not read again, and the service still sees what it
// reported. A gate that refused is evaluated every time.
func TestSurveyGateOnceKeepsOnlyAPass(t *testing.T) {
	ctx := withConvergeSurvey(context.Background(), newConvergeSurvey())
	runs := 0
	gate := func(out io.Writer) error {
		runs++
		fmt.Fprintf(out, "[gate] purser would apply 2 expand migration(s)\n")
		return nil
	}
	for range 3 {
		var out bytes.Buffer
		if err := surveyGateOnce(ctx, &out, "postgres/purser", gate); err != nil {
			t.Fatalf("gate: %v", err)
		}
		if out.String() != "[gate] purser would apply 2 expand migration(s)\n" {
			t.Fatalf("output = %q, want the gate's report every time", out.String())
		}
	}
	if runs != 1 {
		t.Errorf("a passing gate ran %d times for 3 services, want 1", runs)
	}

	refusals := 0
	refuse := func(out io.Writer) error {
		refusals++
		fmt.Fprintln(out, "[gate] missing expand migration 004")
		if refusals < 3 {
			return errors.New("expand migrations missing")
		}
		return nil
	}
	for i := range 4 {
		var out bytes.Buffer
		err := surveyGateOnce(ctx, &out, "postgres/commodore", refuse)
		if (err != nil) != (i < 2) {
			t.Fatalf("attempt %d: err = %v", i+1, err)
		}
		if out.String() == "" {
			t.Fatalf("attempt %d printed nothing; a refusal's report must reach the operator", i+1)
		}
	}
	if refusals != 3 {
		t.Errorf("gate ran %d times, want every refusal re-evaluated and the pass kept: 3", refusals)
	}

	// Another gate has its own answer, and a command without a survey always evaluates.
	other := 0
	_ = surveyGateOnce(ctx, io.Discard, "postgres/bosun", func(io.Writer) error { other++; return nil })                   //nolint:errcheck // counts runs
	_ = surveyGateOnce(context.Background(), io.Discard, "postgres/purser", func(io.Writer) error { other++; return nil }) //nolint:errcheck // counts runs
	_ = surveyGateOnce(context.Background(), io.Discard, "postgres/purser", func(io.Writer) error { other++; return nil }) //nolint:errcheck // counts runs
	if other != 3 {
		t.Errorf("gates ran %d times, want 3", other)
	}
}

// A pass stands for a bounded time, like every other answer: nothing tells the
// command what someone else did to a ledger.
func TestSurveyGateOnceEvaluatesAgainOnceAPassAgedOut(t *testing.T) {
	survey := newConvergeSurvey()
	ctx := withConvergeSurvey(context.Background(), survey)
	runs := 0
	evaluate := func() {
		t.Helper()
		if err := surveyGateOnce(ctx, io.Discard, "postgres/periscope", func(io.Writer) error { runs++; return nil }); err != nil {
			t.Fatalf("gate: %v", err)
		}
	}
	evaluate()
	evaluate()
	if runs != 1 {
		t.Fatalf("gate ran %d times within its age bound, want 1", runs)
	}
	asked := time.Now()
	survey.now = func() time.Time { return asked.Add(surveyAnswerMaxAge + time.Second) }
	evaluate()
	if runs != 2 {
		t.Fatalf("gate ran %d times, want it evaluated again once its pass aged out", runs)
	}
}

// The schema gates of a release's services are read at once before its first
// upgrade, and each upgrade then finds its gate answered.
func TestPrefetchUpgradeSchemaGatesAnswersEveryServiceGate(t *testing.T) {
	origPG, origCH := checkPostgresMigrationGateFn, checkClickHouseMigrationGateFn
	t.Cleanup(func() { checkPostgresMigrationGateFn, checkClickHouseMigrationGateFn = origPG, origCH })
	var pgReads, chReads atomic.Int32
	checkPostgresMigrationGateFn = func(_ context.Context, out io.Writer, _ *resolvedCluster, _ *ssh.Pool, _ *inventory.Manifest, dbName, serviceName, _ string) error {
		pgReads.Add(1)
		if serviceName == "purser" {
			return errors.New("purser is missing an expand migration")
		}
		fmt.Fprintf(out, "[gate] %s reads %s\n", serviceName, dbName)
		return nil
	}
	checkClickHouseMigrationGateFn = func(context.Context, io.Writer, *resolvedCluster, *ssh.Pool, *inventory.Manifest, string, string) error {
		chReads.Add(1)
		return nil
	}

	ctx := withConvergeSurvey(context.Background(), newConvergeSurvey())
	rc := &resolvedCluster{Manifest: &inventory.Manifest{}}
	services := []string{"quartermaster", "commodore", "purser", "periscope-query", "deckhand"}
	wantPG, wantCH := int32(0), int32(0)
	for _, service := range services {
		if serviceIsDatabaseBacked(service) {
			wantPG++
		}
		if serviceDependsOnClickHouse(service) {
			wantCH++
		}
	}
	if wantPG < 3 || wantCH < 1 || serviceIsDatabaseBacked("deckhand") || serviceDependsOnClickHouse("deckhand") {
		t.Fatalf("fixture services no longer cover both engines and a service without one: postgres=%d clickhouse=%d", wantPG, wantCH)
	}
	prefetchUpgradeSchemaGates(ctx, rc, nil, rc.Manifest, "v0.3.17", services)
	if got := pgReads.Load(); got != wantPG {
		t.Fatalf("%d Postgres gates read ahead, want one per database-backed service: %d", got, wantPG)
	}
	if got := chReads.Load(); got != wantCH {
		t.Fatalf("%d ClickHouse gates read ahead, want one per ClickHouse-backed service: %d", got, wantCH)
	}

	var out bytes.Buffer
	if err := runUpgradeSchemaGates(ctx, &out, rc, nil, rc.Manifest, "v0.3.17", "quartermaster", "quartermaster", true, false); err != nil {
		t.Fatalf("quartermaster gate: %v", err)
	}
	if out.String() != "[gate] quartermaster reads quartermaster\n" || pgReads.Load() != wantPG {
		t.Fatalf("quartermaster's upgrade read its gate again (%d reads) or lost its report %q", pgReads.Load(), out.String())
	}
	// The gate that did not pass is evaluated, and refused, by the upgrade itself.
	if err := runUpgradeSchemaGates(ctx, io.Discard, rc, nil, rc.Manifest, "v0.3.17", "purser", "purser", true, false); err == nil || pgReads.Load() != wantPG+1 {
		t.Fatalf("purser gate err = %v after %d reads, want its refusal from a fresh read", err, pgReads.Load())
	}
}
