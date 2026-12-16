package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const sha = "4013ff8a4c0000000000000000000000000000aa"

// fakeGitHub serves the runs and jobs of one commit. Each status read advances the runs by one step of their script,
// and a dispatch adds a workflow_dispatch run.
type fakeGitHub struct {
	mu         sync.Mutex
	runs       []*fakeRun
	dispatches []string
	failReads  int
	clock      *fakeClock
}

type fakeRun struct {
	run   workflowRun
	steps []string // statuses the run reports on successive reads; the last is "completed:<conclusion>"
	jobs  []job
}

func (f *fakeGitHub) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("request without the token: %s", r.URL)
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/workflows/ci.yml/runs"):
			if r.URL.Query().Get("head_sha") != sha {
				t.Errorf("runs listed for %q", r.URL.Query().Get("head_sha"))
			}
			if f.failReads > 0 {
				f.failReads--
				http.Error(w, "unavailable", http.StatusBadGateway)
				return
			}
			var out []workflowRun
			for _, fr := range f.runs {
				if len(fr.steps) > 0 {
					status, conclusion, _ := strings.Cut(fr.steps[0], ":")
					fr.run.Status, fr.run.Conclusion = status, conclusion
					if len(fr.steps) > 1 {
						fr.steps = fr.steps[1:]
					}
				}
				out = append(out, fr.run)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": out})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions/workflows/ci.yml/dispatches"):
			var body struct {
				Ref string `json:"ref"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.dispatches = append(f.dispatches, body.Ref)
			f.runs = append(f.runs, &fakeRun{
				run:   workflowRun{ID: 900, RunNumber: 900, RunAttempt: 1, Event: "workflow_dispatch", HeadSHA: sha, HTMLURL: "https://ci/900", CreatedAt: f.clock.Now()},
				steps: []string{"queued", "in_progress", "completed:success"},
				jobs:  []job{{Name: "Go test", Conclusion: "success"}},
			})
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/actions/runs/"):
			for _, fr := range f.runs {
				if strings.HasSuffix(r.URL.Path, fmt.Sprintf("/runs/%d/jobs", fr.run.ID)) {
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(fr.jobs), "jobs": fr.jobs})
					return
				}
			}
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
}

type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.slept += d
	return nil
}

func newFake(t *testing.T, runs ...*fakeRun) (*fakeGitHub, *client, *fakeClock) {
	t.Helper()
	clk := &fakeClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	f := &fakeGitHub{runs: runs, clock: clk}
	server := httptest.NewServer(f.handler(t))
	t.Cleanup(server.Close)
	return f, &client{api: server.URL, token: "token", http: server.Client()}, clk
}

func opts(mode string, full bool) options {
	return options{repo: "o/r", sha: sha, ref: "v0.3.19-rc5", workflow: "ci.yml", mode: mode, full: full, timeout: time.Hour, poll: time.Minute}
}

func pushRun(id int64, steps []string, jobs ...job) *fakeRun {
	return &fakeRun{
		run:   workflowRun{ID: id, RunNumber: id, RunAttempt: 1, Event: "push", HeadSHA: sha, HTMLURL: fmt.Sprintf("https://ci/%d", id), CreatedAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)},
		steps: steps,
		jobs:  jobs,
	}
}

func TestWaitsForTheMasterRunOfTheCommitWithoutDispatching(t *testing.T) {
	f, c, clk := newFake(t, pushRun(10, []string{"in_progress", "in_progress", "completed:success"}, job{Name: "Go test", Conclusion: "success"}, job{Name: "SDKs", Conclusion: "skipped"}))
	var log bytes.Buffer
	v, err := await(context.Background(), c, opts("gate", false), &log, clk)
	if err != nil {
		t.Fatal(err)
	}
	if v.Run.ID != 10 || v.conclusion() != "success" || len(f.dispatches) != 0 || v.Dispatched {
		t.Fatalf("verdict %+v, dispatches %v", v, f.dispatches)
	}
	if clk.slept != 2*time.Minute {
		t.Errorf("waited %s, want two polls", clk.slept)
	}
	if !strings.Contains(v.summary(), "Skipped by the path filters of this run: SDKs") {
		t.Errorf("summary does not name the path-filtered jobs:\n%s", v.summary())
	}
}

func TestDispatchesCIOnTheTagWhenTheCommitHasNoRun(t *testing.T) {
	f, c, clk := newFake(t)
	v, err := await(context.Background(), c, opts("gate", false), &bytes.Buffer{}, clk)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.dispatches) != 1 || f.dispatches[0] != "v0.3.19-rc5" {
		t.Fatalf("dispatches = %v, want one on the tag", f.dispatches)
	}
	if v.Run.ID != 900 || !v.Dispatched || v.conclusion() != "success" {
		t.Fatalf("verdict %+v", v)
	}
}

// A release candidate's run must end once its commit has a CI run: the staging rollout waits for the Release Platform
// run to complete and has a ci stage of its own for the verdict.
func TestReportReturnsOnceTheCommitHasARunWithoutWaitingForIt(t *testing.T) {
	f, c, clk := newFake(t, pushRun(10, []string{"in_progress"}))
	v, err := await(context.Background(), c, opts("report", false), &bytes.Buffer{}, clk)
	if err != nil {
		t.Fatal(err)
	}
	if v.Run.ID != 10 || clk.slept != 0 || len(f.dispatches) != 0 {
		t.Fatalf("verdict run %d, waited %s, dispatches %v; want run 10 at once", v.Run.ID, clk.slept, f.dispatches)
	}
	var log bytes.Buffer
	if err = v.judge("report", &log); err != nil || !strings.Contains(log.String(), "::notice::CI on "+sha+" is in_progress") {
		t.Fatalf("judge err %v, log:\n%s", err, log.String())
	}

	f, c, clk = newFake(t)
	v, err = await(context.Background(), c, opts("report", false), &bytes.Buffer{}, clk)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.dispatches) != 1 || v.Run.ID != 900 || v.Run.Status == "completed" {
		t.Fatalf("dispatches %v, verdict %+v; want the dispatched run, not yet complete", f.dispatches, v.Run)
	}
}

// Before master runs stopped cancelling each other, an rc commit's run could be cancelled by the next push; such a
// run has no verdict, so CI runs again.
func TestCancelledRunIsReplacedByADispatchedOne(t *testing.T) {
	f, c, clk := newFake(t, pushRun(10, []string{"completed:cancelled"}))
	v, err := await(context.Background(), c, opts("report", false), &bytes.Buffer{}, clk)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.dispatches) != 1 || v.Run.ID != 900 {
		t.Fatalf("dispatches %v, verdict run %d", f.dispatches, v.Run.ID)
	}
}

// A push run skips the jobs its path filters exclude, so a final release asks for a dispatched run of every job.
func TestFinalReleaseIgnoresPushRunsAndRunsEveryJob(t *testing.T) {
	f, c, clk := newFake(t, pushRun(10, []string{"completed:success"}))
	v, err := await(context.Background(), c, opts("gate", true), &bytes.Buffer{}, clk)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.dispatches) != 1 || v.Run.Event != "workflow_dispatch" {
		t.Fatalf("dispatches %v, verdict %+v", f.dispatches, v.Run)
	}
}

func TestFinalReleaseReusesADispatchedRunOfTheCommit(t *testing.T) {
	dispatched := pushRun(20, []string{"completed:success"})
	dispatched.run.Event = "workflow_dispatch"
	f, c, clk := newFake(t, pushRun(10, []string{"completed:failure"}), dispatched)
	v, err := await(context.Background(), c, opts("gate", true), &bytes.Buffer{}, clk)
	if err != nil || len(f.dispatches) != 0 || v.Run.ID != 20 {
		t.Fatalf("err %v, dispatches %v, verdict %+v", err, f.dispatches, v.Run)
	}
}

func TestRedCIFailsTheGateAndOnlyWarnsInReport(t *testing.T) {
	failing := []job{{Name: "Yugabyte query plan budgets", Conclusion: "failure", HTMLURL: "https://ci/10/job/1"}, {Name: "Go test", Conclusion: "success"}}
	for _, mode := range []string{"gate", "report"} {
		_, c, clk := newFake(t, pushRun(10, []string{"completed:failure"}, failing...))
		v, err := await(context.Background(), c, opts(mode, false), &bytes.Buffer{}, clk)
		if err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		err = v.judge(mode, &log)
		if mode == "gate" && err == nil {
			t.Error("a red CI run passed the final release gate")
		}
		if mode == "report" && err != nil {
			t.Errorf("report mode failed on a red CI run: %v", err)
		}
		if !strings.Contains(log.String(), "Yugabyte query plan budgets") || strings.Contains(v.summary(), "- [Go test]") {
			t.Errorf("%s: the summary must list exactly the failed jobs:\n%s", mode, log.String())
		}
	}
}

func TestTransientReadFailuresAreRetried(t *testing.T) {
	f, c, clk := newFake(t, pushRun(10, []string{"completed:success"}))
	f.failReads = maxReadFailures - 1
	if _, err := await(context.Background(), c, opts("gate", false), &bytes.Buffer{}, clk); err != nil {
		t.Fatalf("%d failed reads in a row ended the wait: %v", maxReadFailures-1, err)
	}
	f, c, clk = newFake(t, pushRun(10, []string{"completed:success"}))
	f.failReads = maxReadFailures
	if _, err := await(context.Background(), c, opts("gate", false), &bytes.Buffer{}, clk); err == nil {
		t.Fatal("persistent read failures did not end the wait")
	}
}

func TestRunThatNeverCompletesTimesOutAndFailsTheGate(t *testing.T) {
	_, c, clk := newFake(t, pushRun(10, []string{"in_progress"}))
	v, err := await(context.Background(), c, opts("gate", false), &bytes.Buffer{}, clk)
	if err == nil || !strings.Contains(err.Error(), "did not complete within 1h0m0s") {
		t.Fatalf("err = %v", err)
	}
	if v.conclusion() != "unknown" {
		t.Errorf("verdict of an unfinished run = %s", v.conclusion())
	}
}

func TestRejectsUnknownModeAndMissingInputs(t *testing.T) {
	t.Setenv("GH_TOKEN", "token")
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("GITHUB_SHA", "")
	t.Setenv("GITHUB_REF_NAME", "")
	for _, args := range [][]string{
		{"--repo", "o/r", "--sha", sha, "--ref", "v1.0.0", "--mode", "block"},
		{"--repo", "o/r", "--ref", "v1.0.0"},
	} {
		if err := run(context.Background(), args, &bytes.Buffer{}); err == nil {
			t.Errorf("run(%v) succeeded", args)
		}
	}
}
