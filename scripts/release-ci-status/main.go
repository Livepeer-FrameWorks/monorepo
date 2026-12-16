// Command release-ci-status reports the CI verdict of the commit a release tag points at, for the release workflow.
//
// It looks up the runs of the CI workflow for the commit. A release candidate takes the newest push or dispatched run;
// a final release takes only a dispatched run, because workflow_dispatch runs every CI job while a push run skips the
// jobs its path filters exclude. Without such a run, or when every one was cancelled, it dispatches CI on the tag and
// follows that run. In gate mode it then waits until the run completes and prints the verdict, the run and its failed
// jobs; in report mode it stops once the commit has a run and reports its state, because the staging rollout waits for
// the CI verdict in a stage of its own and must not wait for it behind the release run as well.
//
//	release-ci-status --repo owner/name --sha SHA --ref TAG --mode report|gate [--full] [--workflow ci.yml]
//
// In gate mode a verdict other than success, or no verdict before --timeout, is an error, so the job fails and the
// jobs that need it do not publish. In report mode the verdict is only reported. The token comes from GH_TOKEN or
// GITHUB_TOKEN, the API root from GITHUB_API_URL. It appends verdict= and run_url= to GITHUB_OUTPUT and a summary to
// GITHUB_STEP_SUMMARY when those are set.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "release-ci-status:", err)
		os.Exit(1)
	}
}

type options struct {
	repo, sha, ref, workflow, mode string
	full                           bool
	timeout, poll                  time.Duration
}

func run(ctx context.Context, args []string, log io.Writer) error {
	fs := flag.NewFlagSet("release-ci-status", flag.ContinueOnError)
	var opts options
	fs.StringVar(&opts.repo, "repo", os.Getenv("GITHUB_REPOSITORY"), "repository as owner/name")
	fs.StringVar(&opts.sha, "sha", os.Getenv("GITHUB_SHA"), "commit whose CI verdict is reported")
	fs.StringVar(&opts.ref, "ref", os.Getenv("GITHUB_REF_NAME"), "ref a dispatched CI run checks out (the tag)")
	fs.StringVar(&opts.workflow, "workflow", "ci.yml", "file name of the CI workflow")
	fs.StringVar(&opts.mode, "mode", "report", "report (always succeed) or gate (fail unless CI passed)")
	fs.BoolVar(&opts.full, "full", false, "accept only a dispatched run, which runs every CI job")
	fs.DurationVar(&opts.timeout, "timeout", 5*time.Hour, "how long to wait for the run to complete")
	fs.DurationVar(&opts.poll, "poll", time.Minute, "interval between status reads")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if opts.repo == "" || opts.sha == "" || opts.ref == "" {
		return errors.New("--repo, --sha and --ref are required")
	}
	if opts.mode != "report" && opts.mode != "gate" {
		return fmt.Errorf("--mode is %q, want report or gate", opts.mode)
	}
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	if token == "" {
		return errors.New("GH_TOKEN or GITHUB_TOKEN must be set")
	}
	api := os.Getenv("GITHUB_API_URL")
	if api == "" {
		api = "https://api.github.com"
	}
	c := &client{api: strings.TrimSuffix(api, "/"), token: token, http: &http.Client{Timeout: time.Minute}}
	v, err := await(ctx, c, opts, log, realClock{})
	if v.Run.ID != 0 {
		writeOutputs(v)
	}
	if err != nil {
		return err
	}
	return v.judge(opts.mode, log)
}

type workflowRun struct {
	ID         int64     `json:"id"`
	RunNumber  int64     `json:"run_number"`
	RunAttempt int64     `json:"run_attempt"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	HTMLURL    string    `json:"html_url"`
	CreatedAt  time.Time `json:"created_at"`
}

type job struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
}

type verdict struct {
	Run        workflowRun
	Dispatched bool
	Failed     []job
	Skipped    []string
}

func (v verdict) conclusion() string {
	if v.Run.Status != "completed" {
		return "unknown"
	}
	return v.Run.Conclusion
}

// judge prints the verdict as an annotation and fails in gate mode unless CI passed.
func (v verdict) judge(mode string, log io.Writer) error {
	fmt.Fprintln(log, v.summary())
	if v.conclusion() == "success" {
		fmt.Fprintf(log, "::notice::CI passed on %s: %s\n", v.Run.HeadSHA, v.Run.HTMLURL)
		return nil
	}
	if mode == "gate" {
		fmt.Fprintf(log, "::error::CI on %s is %s: %s\n", v.Run.HeadSHA, v.conclusion(), v.Run.HTMLURL)
		return fmt.Errorf("CI on %s is %s; a final release publishes only from a commit whose CI passed", v.Run.HeadSHA, v.conclusion())
	}
	if v.Run.Status != "completed" {
		fmt.Fprintf(log, "::notice::CI on %s is %s: %s\n", v.Run.HeadSHA, v.Run.Status, v.Run.HTMLURL)
		return nil
	}
	fmt.Fprintf(log, "::warning::CI on %s is %s: %s\n", v.Run.HeadSHA, v.conclusion(), v.Run.HTMLURL)
	return nil
}

func (v verdict) summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "### CI verdict: %s\n\n", v.conclusion())
	how := "found"
	if v.Dispatched {
		how = "dispatched"
	}
	fmt.Fprintf(&b, "CI run [#%d](%s) (%s, %s, attempt %d) on `%s`.\n", v.Run.RunNumber, v.Run.HTMLURL, v.Run.Event, how, v.Run.RunAttempt, v.Run.HeadSHA)
	if len(v.Failed) > 0 {
		b.WriteString("\nFailed jobs:\n")
		for _, j := range v.Failed {
			fmt.Fprintf(&b, "- [%s](%s): %s\n", j.Name, j.HTMLURL, j.Conclusion)
		}
	}
	if len(v.Skipped) > 0 {
		fmt.Fprintf(&b, "\nSkipped by the path filters of this run: %s\n", strings.Join(v.Skipped, ", "))
	}
	return b.String()
}

func writeOutputs(v verdict) {
	if path := os.Getenv("GITHUB_OUTPUT"); path != "" {
		appendFile(path, fmt.Sprintf("verdict=%s\nrun_url=%s\n", v.conclusion(), v.Run.HTMLURL))
	}
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		appendFile(path, v.summary())
	}
}

func appendFile(path, text string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "release-ci-status:", err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		fmt.Fprintln(os.Stderr, "release-ci-status:", err)
	}
}

type clock interface {
	Now() time.Time
	Sleep(context.Context, time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// maxReadFailures is how many status reads in a row may fail before the wait gives up; single failures are network
// or API hiccups that the next poll outlives.
const maxReadFailures = 10

// await finds or dispatches the CI run of the commit and, in gate mode or for a run that already completed, waits
// until it completes.
func await(ctx context.Context, c *client, opts options, log io.Writer, clk clock) (verdict, error) {
	deadline := clk.Now().Add(opts.timeout)
	var v verdict
	var dispatchedAt time.Time
	failures := 0
	for {
		runs, err := c.runs(ctx, opts.repo, opts.workflow, opts.sha)
		if err != nil {
			failures++
			if failures >= maxReadFailures {
				return v, fmt.Errorf("read CI runs: %w", err)
			}
			fmt.Fprintf(log, "read CI runs (attempt %d): %v\n", failures, err)
		} else {
			run, ok := pick(runs, opts.full, dispatchedAt)
			v.Run = run
			switch {
			case ok:
			case v.Dispatched:
				fmt.Fprintf(log, "waiting for the dispatched CI run on %s to appear\n", opts.ref)
			default:
				kind := "push or dispatched"
				if opts.full {
					kind = "dispatched"
				}
				fmt.Fprintf(log, "no %s CI run on %s that was not cancelled; dispatching %s on %s\n", kind, opts.sha, opts.workflow, opts.ref)
				dispatchedAt = clk.Now().Add(-time.Minute)
				if err := c.dispatch(ctx, opts.repo, opts.workflow, opts.ref); err != nil {
					return v, fmt.Errorf("dispatch %s on %s: %w", opts.workflow, opts.ref, err)
				}
				v.Dispatched = true
			}
			switch {
			case v.Run.Status == "completed":
				jobs, err := c.jobs(ctx, opts.repo, v.Run.ID)
				if err == nil {
					v.Failed, v.Skipped = classifyJobs(jobs)
					return v, nil
				}
				failures++
				if failures >= maxReadFailures {
					return v, fmt.Errorf("read jobs of CI run %d: %w", v.Run.ID, err)
				}
				fmt.Fprintf(log, "read jobs of CI run %d (attempt %d): %v\n", v.Run.ID, failures, err)
			case ok:
				failures = 0
				fmt.Fprintf(log, "CI run %s is %s\n", v.Run.HTMLURL, v.Run.Status)
				if opts.mode == "report" {
					return v, nil
				}
			default:
				failures = 0
			}
		}
		if !clk.Now().Before(deadline) {
			return v, fmt.Errorf("CI on %s did not complete within %s", opts.sha, opts.timeout)
		}
		if err := clk.Sleep(ctx, opts.poll); err != nil {
			return v, err
		}
	}
}

// pick chooses the run whose verdict counts: the newest accepted run that was not cancelled, and after a dispatch only
// a dispatched run created since.
func pick(runs []workflowRun, full bool, dispatchedAt time.Time) (workflowRun, bool) {
	var candidates []workflowRun
	for _, r := range runs {
		switch r.Event {
		case "workflow_dispatch":
		case "push":
			if full || !dispatchedAt.IsZero() {
				continue
			}
		default:
			continue
		}
		if r.Status == "completed" && r.Conclusion == "cancelled" {
			continue
		}
		if !dispatchedAt.IsZero() && r.CreatedAt.Before(dispatchedAt) {
			continue
		}
		candidates = append(candidates, r)
	}
	if len(candidates) == 0 {
		return workflowRun{}, false
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].RunNumber > candidates[j].RunNumber })
	return candidates[0], true
}

func classifyJobs(jobs []job) (failed []job, skipped []string) {
	for _, j := range jobs {
		switch j.Conclusion {
		case "success", "neutral":
		case "skipped":
			skipped = append(skipped, j.Name)
		default:
			failed = append(failed, j)
		}
	}
	return failed, skipped
}

type client struct {
	api, token string
	http       *http.Client
}

func (c *client) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (c *client) runs(ctx context.Context, repo, workflow, sha string) ([]workflowRun, error) {
	var page struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?head_sha=%s&per_page=100", repo, url.PathEscape(workflow), url.QueryEscape(sha))
	if err := c.do(ctx, http.MethodGet, path, nil, &page); err != nil {
		return nil, err
	}
	var out []workflowRun
	for _, r := range page.Runs {
		if r.HeadSHA == sha {
			out = append(out, r)
		}
	}
	return out, nil
}

func (c *client) dispatch(ctx context.Context, repo, workflow, ref string) error {
	path := fmt.Sprintf("/repos/%s/actions/workflows/%s/dispatches", repo, url.PathEscape(workflow))
	return c.do(ctx, http.MethodPost, path, map[string]string{"ref": ref}, nil)
}

func (c *client) jobs(ctx context.Context, repo string, runID int64) ([]job, error) {
	var all []job
	for page := 1; ; page++ {
		var resp struct {
			Total int   `json:"total_count"`
			Jobs  []job `json:"jobs"`
		}
		path := fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100&page=%d", repo, runID, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Jobs...)
		if len(resp.Jobs) == 0 || len(all) >= resp.Total {
			return all, nil
		}
	}
}
