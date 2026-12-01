package cmd

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	qmpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A float64 cannot hold this number.
const unpausePlan = `{"batch_size": 12345678901234567890}`

// unpauseResult is the JSON output of `cluster releases target unpause`.
type unpauseResult struct {
	Result       string            `json:"result"`
	EdgeCheck    string            `json:"edge_check"`
	UnclearEdges []string          `json:"unclear_edges"`
	SkippedEdges []string          `json:"skipped_edges"`
	Checked      []string          `json:"confirmed_checked_clusters"`
	Read         []json.RawMessage `json:"read"`
	Now          []json.RawMessage `json:"now"`
	Changes      []string          `json:"changes"`
	Warning      string            `json:"warning"`
}

func (f *releaseTargetSyncFixture) unpause(t *testing.T, args ...string) (unpauseResult, error) {
	t.Helper()
	stdout, err := f.targetCommand(t, true, append([]string{"unpause"}, args...)...)
	var got unpauseResult
	if jsonErr := json.Unmarshal([]byte(stdout), &got); jsonErr != nil {
		t.Fatalf("stdout is not one JSON document: %v (command error: %v)\n%s", jsonErr, err, stdout)
	}
	return got, err
}

// newUnpauseFixture has media-eu paused. media-us is unpaused on the same
// release, so the operator must name it.
func newUnpauseFixture(t *testing.T) *releaseTargetSyncFixture {
	t.Helper()
	return newReleaseTargetSyncFixture(t,
		stableTarget("media-eu", syncOldRelease, unpausePlan, true),
		stableTarget("media-us", syncOldRelease, "{}", false))
}

// wantNoUnpause checks that no save was sent.
func (f *releaseTargetSyncFixture) wantNoUnpause(t *testing.T) {
	t.Helper()
	f.as(func() {
		if len(f.attempts) != 0 || len(f.writes) != 0 {
			t.Errorf("attempts = %v, writes = %v, want none", f.attempts, f.writes)
		}
	})
}

func TestTargetUnpauseSendsOneRequest(t *testing.T) {
	for _, tc := range []struct {
		name, flag, typed string
		us                *qmpb.ClusterReleaseTarget
		want              []string
	}{
		{"flag", "media-us", "", stableTarget("media-us", syncOldRelease, "{}", false), []string{"media-us"}},
		{"typed", "", "media-us\n", stableTarget("media-us", syncOldRelease, "{}", false), []string{"media-us"}},
		{"other follows another channel", "media-us", "", &qmpb.ClusterReleaseTarget{ClusterId: "media-us", Channel: "rc", RolloutPlanJson: "{}"}, []string{"media-us"}},
		{"other is paused", "none", "", stableTarget("media-us", syncOldRelease, "{}", true), nil},
		{"none typed", "", "none\n", stableTarget("media-us", syncOldRelease, "{}", true), nil},
		{"other is on another release", "none", "", stableTarget("media-us", "v9.0.0", "{}", false), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, unpausePlan, true), tc.us)
			f.stdin = tc.typed
			before := f.describe("media-us")
			var expected []*qmpb.ClusterReleaseTarget
			f.as(func() {
				for _, cluster := range []string{"media-eu", "media-us"} {
					expected = append(expected, proto.Clone(f.targets[cluster]).(*qmpb.ClusterReleaseTarget))
				}
			})
			args := []string{"--cluster-id", "media-eu"}
			if tc.flag != "" {
				args = append(args, "--confirm-checked-clusters", tc.flag)
			}
			got, err := f.unpause(t, args...)
			if err != nil || got.Result != "unpaused" || got.EdgeCheck != "clear" || !slices.Equal(got.Checked, tc.want) || len(got.Read) != 2 || len(got.Now) != 2 {
				t.Fatalf("unpause = %+v, %v", got, err)
			}
			for _, text := range []string{"do not prove", "target set", "can start"} {
				if !strings.Contains(got.Warning, text) {
					t.Errorf("warning has no %q: %s", text, got.Warning)
				}
			}
			if strings.Contains(got.Warning, "has finished") {
				t.Errorf("warning says that a cluster has finished: %s", got.Warning)
			}
			want := &qmpb.SetClusterReleaseTargetRequest{Unpause: &qmpb.UnpauseClusterReleaseTarget{
				ClusterId: "media-eu", Expected: expected, CheckedClusterIds: tc.want}}
			f.as(func() {
				if len(f.attempts) != 1 || !proto.Equal(f.attempts[0], want) {
					t.Errorf("sent %v, want only %v", f.attempts, want)
				}
				if !slices.Equal(f.writes, []string{"unpause media-eu"}) {
					t.Errorf("writes = %v", f.writes)
				}
			})
			f.want(t, "media-eu", "stable/"+syncOldRelease+" paused=false plan="+unpausePlan)
			f.want(t, "media-us", before)
		})
	}
}

// The names must be exactly the clusters that can be on the release, however
// they are given, and nothing replaces them.
func TestTargetUnpauseNeedsTheExactNames(t *testing.T) {
	for _, names := range []string{"", "none", "media-eu", "media-us,media-eu", "media-us,media-us", "media-us,", "MEDIA-US", "media", "all", "yes", "none,media-us"} {
		for _, typed := range []bool{false, true} {
			f := newUnpauseFixture(t)
			args := []string{"--cluster-id", "media-eu"}
			if typed {
				f.stdin = names + "\n"
			} else {
				args = append(args, "--confirm-checked-clusters="+names)
				f.stdin = "media-us\n" // The flag's wrong names are never asked for again.
			}
			got, err := f.unpause(t, args...)
			if err == nil || got.Result != "not_confirmed" || got.EdgeCheck != "not_checked" {
				t.Errorf("%q typed=%t: %+v, %v, want not_confirmed", names, typed, got, err)
			}
			f.wantNoUnpause(t)
		}
	}
	// No input at all is not a confirmation, also when no cluster must be named.
	for _, paused := range []bool{false, true} {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", true), stableTarget("media-us", syncOldRelease, "{}", paused))
		if got, err := f.unpause(t, "--cluster-id", "media-eu"); err == nil || got.Result != "not_confirmed" {
			t.Errorf("no input: %+v, %v", got, err)
		}
		f.wantNoUnpause(t)
	}
}

func TestTargetUnpauseRefusesOtherTargets(t *testing.T) {
	eu, us := stableTarget("media-eu", syncOldRelease, "{}", true), stableTarget("media-us", syncOldRelease, "{}", true)
	outside := stableTarget("media-customer", syncOldRelease, "{}", true)
	for name, tc := range map[string]struct {
		cluster string
		targets []*qmpb.ClusterReleaseTarget
		want    string
	}{
		"no cluster":           {"", []*qmpb.ClusterReleaseTarget{eu, us}, "--cluster-id is required"},
		"outside the manifest": {"media-customer", []*qmpb.ClusterReleaseTarget{eu, us, outside}, "not in the selected manifest"},
		"no target":            {"media-eu", []*qmpb.ClusterReleaseTarget{us}, "media-eu has no target"},
		"other has no target":  {"media-eu", []*qmpb.ClusterReleaseTarget{eu}, "media-us has no target"},
		"not paused":           {"media-eu", []*qmpb.ClusterReleaseTarget{stableTarget("media-eu", syncOldRelease, "{}", false), us}, "not paused"},
		"follows its channel":  {"media-eu", []*qmpb.ClusterReleaseTarget{stableTarget("media-eu", "", "{}", true), us}, "follows its channel"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, tc.targets...)
			stdout, err := f.targetCommand(t, true, "unpause", "--cluster-id", tc.cluster, "--confirm-checked-clusters", "none")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(stdout, `"unpaused"`) {
				t.Errorf("unpause = %v, want %q\n%s", err, tc.want, stdout)
			}
			f.wantNoUnpause(t)
		})
	}

	f := newUnpauseFixture(t)
	f.useUserContext(t)
	if stdout, err := f.targetCommand(t, true, "unpause", "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us"); err == nil {
		t.Errorf("a user context unpaused a target: %s", stdout)
	}
	f.wantNoUnpause(t)
}

// An unclear edge in either cluster stops the unpause. Nothing skips that.
func TestTargetUnpauseRefusesUnclearEdges(t *testing.T) {
	for _, tc := range unclearEdges() {
		for _, cluster := range []string{"media-eu", "media-us"} {
			t.Run(tc.name+", unpausing "+cluster, func(t *testing.T) {
				f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", true), stableTarget("media-us", syncOldRelease, "{}", true))
				tc.change(f.fleet)
				f.stdin = strings.Repeat(cluster+"\n", 5)
				got, err := f.unpause(t, "--cluster-id", cluster, "--confirm-checked-clusters", "none")
				if err == nil || !strings.Contains(err.Error(), tc.want) || got.Result != "refused" || got.EdgeCheck != "unclear" ||
					!strings.Contains(strings.Join(got.UnclearEdges, "\n"), "cluster media-eu: ") {
					t.Errorf("unpause = %+v, %v, want refused with %q", got, err, tc.want)
				}
				f.wantNoUnpause(t)
			})
		}
	}
	f := newUnpauseFixture(t)
	if _, err := f.targetCommand(t, true, "unpause", "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us", "--accept-update-may-get-stuck"); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Errorf("%v, want no flag that skips the check", err)
	}

	f = newUnpauseFixture(t)
	node, _ := healthyEdge("media-us")
	node.NodeId, node.Status = "edge-removed", "evicted"
	f.fleet.nodes = append(f.fleet.nodes, node)
	got, err := f.unpause(t, "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us")
	if err != nil || len(got.SkippedEdges) != 1 || !strings.Contains(got.SkippedEdges[0], "edge-removed") || !strings.Contains(got.SkippedEdges[0], "does not prove") {
		t.Errorf("unpause with a removed edge = %+v, %v", got, err)
	}
}

// Any change to any target since the first read stops the unpause: before the
// save by the command, and after that by Quartermaster.
func TestTargetUnpauseStopsWhenATargetChanges(t *testing.T) {
	changes := map[string]func(*releaseTargetSyncFixture){
		"own plan":         func(f *releaseTargetSyncFixture) { f.put(stableTarget("media-eu", syncOldRelease, "{}", true)) },
		"own time only":    func(f *releaseTargetSyncFixture) { f.put(f.targets["media-eu"]) },
		"own missing":      func(f *releaseTargetSyncFixture) { delete(f.targets, "media-eu") },
		"other paused":     func(f *releaseTargetSyncFixture) { f.put(stableTarget("media-us", syncOldRelease, "{}", true)) },
		"other time only":  func(f *releaseTargetSyncFixture) { f.put(f.targets["media-us"]) },
		"other is missing": func(f *releaseTargetSyncFixture) { delete(f.targets, "media-us") },
	}
	for name, change := range changes {
		for _, late := range []bool{false, true} {
			f := newUnpauseFixture(t)
			apply := func() { f.as(func() { change(f) }) }
			if late {
				f.before = func(step string) error {
					if step == "set media-eu" {
						apply()
					}
					return nil
				}
			} else {
				changed := false
				f.fleet.onStatus = func() {
					if !changed {
						changed = true
						apply()
					}
				}
			}
			got, err := f.unpause(t, "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us")
			wantResult := "changed"
			if late {
				wantResult = "unconfirmed"
			}
			if err == nil || got.Result != wantResult || !strings.Contains(err.Error(), "read the targets again") && !strings.Contains(err.Error(), "read every target again") {
				t.Errorf("%s late=%t: %+v, %v, want %s", name, late, got, err, wantResult)
			}
			f.as(func() {
				if len(f.writes) != 0 || late != (len(f.attempts) == 1) {
					t.Errorf("%s late=%t: attempts = %v, writes = %v", name, late, f.attempts, f.writes)
				}
			})
		}
	}
}

// The same two commands run from the same read, in either order: only the
// first unpauses a cluster.
func TestTargetUnpauseOnlyOneOfTwoOperatorsSucceeds(t *testing.T) {
	for _, first := range []string{"media-eu", "media-us"} {
		second := map[string]string{"media-eu": "media-us", "media-us": "media-eu"}[first]
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", true), stableTarget("media-us", syncOldRelease, "{}", true))
		f.before = func(step string) error {
			if step == "set "+second {
				f.as(func() {
					next := proto.Clone(f.targets[first]).(*qmpb.ClusterReleaseTarget)
					next.Paused = false
					f.put(next)
				})
			}
			return nil
		}
		got, err := f.unpause(t, "--cluster-id", second, "--confirm-checked-clusters", "none")
		if status.Code(err) != codes.FailedPrecondition || got.Result != "unconfirmed" {
			t.Errorf("second unpause = %+v, %v", got, err)
		}
		f.want(t, first, "stable/"+syncOldRelease+" paused=false plan={}")
		f.want(t, second, "stable/"+syncOldRelease+" paused=true plan={}")

		// The old confirmation no longer fits what a new run reads.
		f.before = nil
		if got, err := f.unpause(t, "--cluster-id", second, "--confirm-checked-clusters", "none"); err == nil || got.Result != "not_confirmed" {
			t.Errorf("new run with the old confirmation = %+v, %v", got, err)
		}
		if got, err := f.unpause(t, "--cluster-id", second, "--confirm-checked-clusters", first); err != nil || got.Result != "unpaused" {
			t.Errorf("new run = %+v, %v", got, err)
		}
	}
}

// A lost reply is sent once and never reported as saved or not saved.
func TestTargetUnpauseAfterALostReply(t *testing.T) {
	for _, lost := range []error{
		status.Error(codes.Unavailable, "connection error: desc = transport: reply lost"),
		status.Error(codes.DeadlineExceeded, "timeout"),
		status.Error(codes.Internal, "unpause release target: commit failed"),
	} {
		for _, saved := range []bool{false, true} {
			for _, unread := range []bool{false, true} {
				f := newUnpauseFixture(t)
				sends := 0
				f.before = func(step string) error {
					switch {
					case step == "set media-eu":
						sends++
						if !saved {
							return lost
						}
					case strings.HasPrefix(step, "get ") && sends > 0 && unread:
						return status.Error(codes.Internal, "read failed")
					}
					return nil
				}
				f.after = func(step string) error {
					if step == "set media-eu" {
						return lost
					}
					return nil
				}
				got, err := f.unpause(t, "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us")
				if err == nil || got.Result != "unconfirmed" || sends != 1 || unread != (got.Now == nil) {
					t.Fatalf("saved=%t: %+v, %v after %d sends", saved, got, err, sends)
				}
				for _, text := range []string{"can still be saved", "read every target again"} {
					if !strings.Contains(err.Error(), text) {
						t.Errorf("error has no %q: %v", text, err)
					}
				}
				f.before, f.after = nil, nil
				if got, err = f.unpause(t, "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us"); saved && (err == nil || got.Result != "refused") || !saved && err != nil {
					t.Errorf("new run after saved=%t: %+v, %v", saved, got, err)
				}
			}
		}
	}
}

// An older Quartermaster refuses the request, and nothing else is sent.
func TestTargetUnpauseStopsAtAnOlderServer(t *testing.T) {
	f := newUnpauseFixture(t)
	f.oldServer = true
	got, err := f.unpause(t, "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us")
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "does not support unpause") || got.Result != "refused" {
		t.Errorf("unpause = %+v, %v", got, err)
	}
	f.wantNoUnpause(t)
	if f.bothFields {
		t.Error("the request set more than one field")
	}
	f.want(t, "media-eu", "stable/"+syncOldRelease+" paused=true plan="+unpausePlan)
}

// A change right after the save is reported, and nothing is put back.
func TestTargetUnpauseReportsLaterChanges(t *testing.T) {
	for _, cluster := range []string{"media-eu", "media-us"} {
		f := newUnpauseFixture(t)
		f.after = func(step string) error {
			if step == "set media-eu" {
				f.as(func() { f.put(stableTarget(cluster, "v9.0.0", "{}", false)) })
			}
			return nil
		}
		got, err := f.unpause(t, "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us")
		if err == nil || got.Result != "changed" || !strings.Contains(strings.Join(got.Changes, "\n"), cluster+": version "+syncOldRelease+" -> v9.0.0") {
			t.Errorf("change of %s after the save: %+v, %v", cluster, got, err)
		}
		f.want(t, cluster, "stable/v9.0.0 paused=false plan={}")
	}
}

func TestTargetUnpauseTextOutput(t *testing.T) {
	f := newUnpauseFixture(t)
	stdout, err := f.targetCommand(t, false, "unpause", "--cluster-id", "media-eu", "--confirm-checked-clusters", "media-us")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"cluster=media-eu result=unpaused", "now: cluster=media-eu", "now: cluster=media-us", "edge check: clear",
		"confirmed as checked by the operator: media-us", "does not prove"} {
		if !strings.Contains(stdout, text) {
			t.Errorf("output has no %q:\n%s", text, stdout)
		}
	}
}
