package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
)

// kafkaReleaseManifest declares three controllers (kc-1..3, ids 1-3) and three
// brokers (kb-1..3, ids 11-13) in one Kafka cluster.
func kafkaReleaseManifest() *inventory.Manifest {
	hosts := map[string]inventory.Host{}
	for _, name := range []string{"kc-1", "kc-2", "kc-3", "kb-1", "kb-2", "kb-3"} {
		hosts[name] = serviceHost(name)
	}
	return &inventory.Manifest{
		Profile: "dev",
		Hosts:   hosts,
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled: true, Mode: "native",
				Controllers: []inventory.KafkaController{{Host: "kc-1", ID: 1}, {Host: "kc-2", ID: 2}, {Host: "kc-3", ID: 3}},
				Brokers:     []inventory.KafkaBroker{{Host: "kb-1", ID: 11}, {Host: "kb-2", ID: 12}, {Host: "kb-3", ID: 13}},
			},
		},
	}
}

// fakeKafkaCluster answers health reads for one cluster. A changed host
// reports as not caught up for the next lagReads reads; hosts in broken never
// recover once changed; hosts in down are not caught up, and a down broker
// does not answer, until their role changed them. urp lists under-replicated
// partitions no single host accounts for.
type fakeKafkaCluster struct {
	log      *serviceEventLog
	mu       sync.Mutex
	lagReads int
	pending  map[string]int
	broken   map[string]bool
	down     map[string]bool
	changed  map[string]bool
	urp      []string
	// stages is what every node last rendered; empty reads enforced.
	stages string
}

func (f *fakeKafkaCluster) AuthStages(_ context.Context, cluster *kafkaClusterView) ([]string, error) {
	stage := f.stages
	if stage == "" {
		stage = kafkaAuthEnforced
	}
	return slices.Repeat([]string{stage}, len(cluster.Controllers)+len(cluster.Brokers)), nil
}

func (f *fakeKafkaCluster) afterProvision(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	host := key[strings.LastIndex(key, ":")+1:]
	if f.pending == nil {
		f.pending = map[string]int{}
		f.changed = map[string]bool{}
	}
	f.pending[host] = f.lagReads
	f.changed[host] = true
}

func (f *fakeKafkaCluster) Health(_ context.Context, broker *orchestrator.Task) (kafkaReleaseHealth, error) {
	f.log.add("health:" + broker.Host)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down[broker.Host] && !f.changed[broker.Host] {
		return kafkaReleaseHealth{}, errors.New("connection refused")
	}
	unhealthy := func(host string) bool {
		return f.pending[host] > 0 || (f.broken[host] && f.changed[host]) || (f.down[host] && !f.changed[host])
	}
	var health kafkaReleaseHealth
	for _, label := range f.urp {
		health.UnderReplicated = append(health.UnderReplicated, kafkaPartition{Label: label})
	}
	for i, host := range []string{"kc-1", "kc-2", "kc-3"} {
		voter := kafkaQuorumVoter{NodeID: i + 1, Status: "Follower"}
		if i == 0 {
			voter.Status = "Leader"
		}
		if unhealthy(host) {
			voter.Lag = 5000
		}
		health.Voters = append(health.Voters, voter)
	}
	brokerIDs := []int{11, 12, 13}
	for i, host := range []string{"kb-1", "kb-2", "kb-3"} {
		if unhealthy(host) {
			isr := slices.DeleteFunc(slices.Clone(brokerIDs), func(id int) bool { return id == brokerIDs[i] })
			health.UnderReplicated = append(health.UnderReplicated, kafkaPartition{Label: "analytics_events/0", Replicas: brokerIDs, ISR: isr})
		}
	}
	for host, reads := range f.pending {
		if reads > 0 {
			f.pending[host] = reads - 1
		}
	}
	return health, nil
}

func runKafkaReleaseConvergence(t *testing.T, cluster *fakeKafkaCluster, converged map[string]bool, dryRun bool) serviceConvergenceRun {
	t.Helper()
	fake := &serviceReleaseProvisioner{log: cluster.log, converged: converged, afterProvision: cluster.afterProvision}
	return runServiceConvergence(t, kafkaReleaseManifest(), fake, &releaseServiceOps{kafka: cluster}, dryRun)
}

func TestReleaseKafkaConvergencePlansControllersThenBrokers(t *testing.T) {
	manifest := kafkaReleaseManifest()
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	steps := planReleaseHostConvergence(plan, manifest)
	var got []string
	for _, step := range steps {
		if step.Kind == releaseHostStepNodeBaseline {
			continue
		}
		got = append(got, step.Kind+":"+step.Group+":"+step.Task.Type+":"+step.Label)
	}
	want := []string{
		"service:kafka:kafka-controller:kc-1", "service:kafka:kafka-controller:kc-2", "service:kafka:kafka-controller:kc-3",
		"service:kafka:kafka:kb-1", "service:kafka:kafka:kb-2", "service:kafka:kafka:kb-3",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("steps = %v\nwant    %v", got, want)
	}
	var out bytes.Buffer
	writeReleaseHostConvergencePlan(&out, "1. pre-upgrade host convergence", manifest, steps, "")
	if !strings.Contains(out.String(), "· Kafka primary, one host at a time, each gated on a quorum leader with every controller caught up and no under-replicated or unavailable partition: controllers kc-1 -> kc-2 -> kc-3, then brokers kb-1 -> kb-2 -> kb-3") {
		t.Fatalf("plan output:\n%s", out.String())
	}
}

// Every changed host is gated on a healthy cluster before its role runs and
// waits for the cluster to recover before the next host; a converged host is
// neither changed nor gated.
func TestReleaseKafkaConvergenceRollsOneHostAtATimeBehindHealthGates(t *testing.T) {
	cluster := &fakeKafkaCluster{log: &serviceEventLog{}, lagReads: 2}
	run := runKafkaReleaseConvergence(t, cluster, map[string]bool{"kafka-controller:kc-2": true, "kafka:kb-1": true}, false)
	if run.err != nil {
		t.Fatalf("run: %v\n%s", run.err, run.out)
	}
	var provisions []string
	for _, event := range run.events {
		if strings.HasPrefix(event, "provision:") {
			provisions = append(provisions, event)
		}
	}
	wantProvisions := []string{"provision:kafka-controller:kc-1", "provision:kafka-controller:kc-3", "provision:kafka:kb-2", "provision:kafka:kb-3"}
	if !slices.Equal(provisions, wantProvisions) {
		t.Fatalf("provisions = %v, want %v", provisions, wantProvisions)
	}
	// Each change reads health once before (healthy) and, after it, until
	// the host has caught up: two lagging reads and one healthy one.
	for _, changed := range []string{"provision:kafka-controller:kc-1", "provision:kafka:kb-2"} {
		i := slices.Index(run.events, changed)
		if i < 1 || !strings.HasPrefix(run.events[i-1], "health:") {
			t.Fatalf("%s was not gated on cluster health first: %v", changed, run.events)
		}
		after := run.events[i+1 : i+4]
		for _, event := range after {
			if !strings.HasPrefix(event, "health:") {
				t.Fatalf("%s: next host started before the cluster recovered: %v", changed, run.events)
			}
		}
	}
	// A broker's health is read through another broker while it restarts.
	i := slices.Index(run.events, "provision:kafka:kb-2")
	if run.events[i+1] == "health:kb-2" {
		t.Fatalf("health after changing kb-2 was read through kb-2 itself: %v", run.events)
	}
}

func TestReleaseKafkaConvergenceStopsWhenAHostDoesNotRecover(t *testing.T) {
	cluster := &fakeKafkaCluster{log: &serviceEventLog{}, broken: map[string]bool{"kc-2": true}}
	run := runKafkaReleaseConvergence(t, cluster, nil, false)
	if run.err == nil || !strings.Contains(run.err.Error(), "controller 2 trails the quorum leader by 5000 records") || !strings.Contains(run.err.Error(), "controller on kc-2") {
		t.Fatalf("err = %v, want a quorum gate failure after kc-2", run.err)
	}
	for _, event := range run.events {
		if event == "provision:kafka-controller:kc-3" || strings.HasPrefix(event, "provision:kafka:") {
			t.Fatalf("a host after kc-2 was changed: %v", run.events)
		}
	}
}

func TestReleaseKafkaConvergenceRefusesToChangeAnUnhealthyCluster(t *testing.T) {
	cluster := &fakeKafkaCluster{log: &serviceEventLog{}, urp: []string{"service_events/2"}}
	run := runKafkaReleaseConvergence(t, cluster, nil, false)
	if run.err == nil || !strings.Contains(run.err.Error(), "before changing kc-1") || !strings.Contains(run.err.Error(), "1 under-replicated partition(s) (service_events/2)") {
		t.Fatalf("err = %v, want the pre-change gate to refuse", run.err)
	}
	for _, event := range run.events {
		if strings.HasPrefix(event, "provision:") {
			t.Fatalf("a host changed while partitions were under-replicated: %v", run.events)
		}
	}
}

// A host that is down while the rest of the cluster is healthy is changed:
// changing it takes nothing more down, and the change may be its repair. The
// gate after the change still requires the whole cluster to recover.
func TestReleaseKafkaConvergenceRepairsADownHostWhileTheRestIsHealthy(t *testing.T) {
	everyHost := []string{"kafka-controller:kc-1", "kafka-controller:kc-2", "kafka-controller:kc-3", "kafka:kb-1", "kafka:kb-2", "kafka:kb-3"}
	for _, tc := range []struct {
		host, key, problem string
	}{
		{"kc-2", "kafka-controller:kc-2", "controller 2 trails the quorum leader by 5000 records"},
		{"kb-2", "kafka:kb-2", "1 under-replicated partition(s) (analytics_events/0), out of sync only on kb-2"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			converged := map[string]bool{}
			for _, key := range everyHost {
				converged[key] = key != tc.key
			}
			cluster := &fakeKafkaCluster{log: &serviceEventLog{}, down: map[string]bool{tc.host: true}}
			run := runKafkaReleaseConvergence(t, cluster, converged, false)
			if run.err != nil {
				t.Fatalf("run: %v\n%s", run.err, run.out)
			}
			if !slices.Contains(run.events, "provision:"+tc.key) {
				t.Fatalf("%s was not changed: %v", tc.host, run.events)
			}
			if !strings.Contains(run.out, "changing "+tc.host+" while it is unhealthy") || !strings.Contains(run.out, tc.problem) {
				t.Fatalf("output does not name %s and its problem %q:\n%s", tc.host, tc.problem, run.out)
			}
		})
	}
}

func TestReleaseKafkaConvergenceStopsWhenADownHostStaysDown(t *testing.T) {
	cluster := &fakeKafkaCluster{log: &serviceEventLog{}, down: map[string]bool{"kb-2": true}, broken: map[string]bool{"kb-2": true}}
	converged := map[string]bool{"kafka-controller:kc-1": true, "kafka-controller:kc-2": true, "kafka-controller:kc-3": true, "kafka:kb-1": true, "kafka:kb-3": true}
	run := runKafkaReleaseConvergence(t, cluster, converged, false)
	if run.err == nil || !strings.Contains(run.err.Error(), "recover after changing kb-2") || !strings.Contains(run.err.Error(), "out of sync only on kb-2") {
		t.Fatalf("err = %v, want the post-change gate to fail on kb-2", run.err)
	}
}

// Problems another host accounts for still hold a change back: changing kc-1
// while kc-2 or kb-3 is down would take a second host down.
func TestReleaseKafkaConvergenceRefusesWhileAnotherHostIsDown(t *testing.T) {
	for _, tc := range []struct {
		down, problem string
	}{
		{"kc-2", "controller 2 trails the quorum leader by 5000 records"},
		{"kb-3", "1 under-replicated partition(s) (analytics_events/0), out of sync only on kb-3"},
	} {
		t.Run(tc.down, func(t *testing.T) {
			cluster := &fakeKafkaCluster{log: &serviceEventLog{}, down: map[string]bool{tc.down: true}}
			run := runKafkaReleaseConvergence(t, cluster, nil, false)
			if run.err == nil || !strings.Contains(run.err.Error(), "before changing kc-1") || !strings.Contains(run.err.Error(), tc.problem) {
				t.Fatalf("err = %v, want the pre-change gate to refuse on %q", run.err, tc.problem)
			}
			for _, event := range run.events {
				if strings.HasPrefix(event, "provision:") {
					t.Fatalf("a host changed while %s was down: %v", tc.down, run.events)
				}
			}
		})
	}
}

func TestReleaseKafkaConvergenceDryRunNeitherChangesNorProbes(t *testing.T) {
	cluster := &fakeKafkaCluster{log: &serviceEventLog{}}
	run := runKafkaReleaseConvergence(t, cluster, map[string]bool{"kafka:kb-3": true}, true)
	if run.err != nil {
		t.Fatalf("dry-run: %v", run.err)
	}
	if len(run.events) != 0 {
		t.Fatalf("dry-run acted: %v", run.events)
	}
	if strings.Count(run.out, "[DRY-RUN] would converge") != 5 || !strings.Contains(run.out, "already converged; would skip") {
		t.Fatalf("dry-run output:\n%s", run.out)
	}
}

func TestReleaseKafkaConvergenceReadsThroughAnotherBrokerWhenOneIsDown(t *testing.T) {
	ops := &failingKafkaOps{down: "kb-2"}
	cluster := kafkaConvergenceCluster{Label: "primary", Controllers: []*orchestrator.Task{{Host: "kc-1"}}, Brokers: []*orchestrator.Task{{Host: "kb-1"}, {Host: "kb-2"}}}
	problems := kafkaClusterProblems(context.Background(), ops, cluster, kafkaNodeHosts{}, cluster.Brokers[0])
	want := []serviceProblem{
		{Host: "kb-2", Detail: "no broker answered (kb-2: connection refused)"},
		{Host: "kb-1", Detail: "no broker answered (kb-1: connection refused)"},
	}
	if !slices.Equal(problems, want) {
		t.Fatalf("problems = %v, want each unanswering broker attributed to its host (kb-2 down, kb-1 is the target and answers last)", problems)
	}
	if !slices.Equal(ops.asked, []string{"kb-2", "kb-1"}) {
		t.Fatalf("asked %v, want the other broker first", ops.asked)
	}
}

// The only broker of a cluster not answering is a problem of its host alone,
// so it can still be changed.
func TestReleaseKafkaConvergenceAttributesTheOnlyUnansweringBrokerToItsHost(t *testing.T) {
	ops := &failingKafkaOps{}
	cluster := kafkaConvergenceCluster{Label: "primary", Controllers: []*orchestrator.Task{{Host: "k-1"}}, Brokers: []*orchestrator.Task{{Host: "k-1"}}}
	problems := kafkaClusterProblems(context.Background(), ops, cluster, kafkaNodeHosts{}, cluster.Brokers[0])
	if len(problems) != 1 || problems[0].Host != "k-1" {
		t.Fatalf("problems = %v, want one problem of k-1", problems)
	}
}

func TestKafkaReleaseHealthAttributesProblemsToHosts(t *testing.T) {
	nodes := kafkaNodeHosts{
		Controllers: map[int]string{1: "c-1", 2: "c-2", 3: "c-3"},
		Brokers:     map[int]string{11: "b-1", 12: "b-2", 13: "b-3"},
	}
	health := kafkaReleaseHealth{
		Voters: []kafkaQuorumVoter{{NodeID: 1, Status: "Leader"}, {NodeID: 2, Lag: 500, Status: "Follower"}},
		UnderReplicated: []kafkaPartition{
			{Label: "t/0", Replicas: []int{11, 12, 13}, ISR: []int{11, 13}},
			{Label: "t/1", Replicas: []int{11, 12, 13}, ISR: []int{11}},
			{Label: "t/2"},
		},
		Unavailable: []kafkaPartition{
			{Label: "u/0", Replicas: []int{13}, ISR: []int{13}},
			{Label: "u/1", Replicas: []int{12, 13}},
		},
	}
	want := []serviceProblem{
		{Host: "c-2", Detail: "controller 2 trails the quorum leader by 500 records"},
		{Host: "c-3", Detail: "controller 3 on c-3 is not in the quorum (2 of 3 controllers are)"},
		{Host: "b-2", Detail: "1 under-replicated partition(s) (t/0), out of sync only on b-2"},
		{Detail: "2 under-replicated partition(s) (t/1, t/2)"},
		{Host: "b-3", Detail: "1 unavailable partition(s) (u/0), replicated only on b-3"},
		{Detail: "1 unavailable partition(s) (u/1)"},
	}
	if got := health.problems(nodes); !slices.Equal(got, want) {
		t.Fatalf("problems =\n%v\nwant\n%v", got, want)
	}

	// A quorum without a leader is one host's problem only when every
	// controller runs there.
	leaderless := kafkaReleaseHealth{Voters: []kafkaQuorumVoter{{NodeID: 1, Status: "Follower"}}}
	if got := leaderless.problems(kafkaNodeHosts{Controllers: map[int]string{1: "c-1"}}); !slices.Equal(got, []serviceProblem{{Host: "c-1", Detail: "0 controller quorum leader(s)"}}) {
		t.Fatalf("single controller: %v", got)
	}
	if got := leaderless.problems(kafkaNodeHosts{Controllers: map[int]string{1: "c-1", 2: "c-2"}}); len(got) == 0 || got[0] != (serviceProblem{Detail: "0 controller quorum leader(s)"}) {
		t.Fatalf("two controllers: %v", got)
	}
}

type failingKafkaOps struct {
	down  string
	asked []string
}

func (o *failingKafkaOps) AuthStages(context.Context, *kafkaClusterView) ([]string, error) {
	return nil, nil
}

func (o *failingKafkaOps) Health(_ context.Context, broker *orchestrator.Task) (kafkaReleaseHealth, error) {
	o.asked = append(o.asked, broker.Host)
	return kafkaReleaseHealth{}, errors.New("connection refused")
}

// Output of kafka-metadata-quorum describe --replication and kafka-topics
// --describe from Kafka 4.2.
func TestParseKafkaReleaseHealth(t *testing.T) {
	out := "== quorum\n" +
		"NodeId\tDirectoryId           \tLogEndOffset\tLag\tLastFetchTimestamp\tLastCaughtUpTimestamp\tStatus\t\n" +
		"1     \tAAAAAAAAAAAAAAAAAAAAAA\t19          \t0  \t1790545103065     \t1790545103065        \tLeader\t\n" +
		"2     \tBBBBBBBBBBBBBBBBBBBBBB\t12          \t7  \t1790545103065     \t1790545103065        \tFollower\t\n" +
		"11    \tCCCCCCCCCCCCCCCCCCCCCC\t19          \t0  \t1790545103065     \t1790545103065        \tObserver\t\n" +
		"== under-replicated\n" +
		"\tTopic: t1\tPartition: 1\tLeader: 1\tReplicas: 1,2\tIsr: 1\tElr: \tLastKnownElr: \n" +
		"== unavailable\n"
	health, err := parseKafkaReleaseHealth(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []kafkaQuorumVoter{{NodeID: 1, Lag: 0, Status: "Leader"}, {NodeID: 2, Lag: 7, Status: "Follower"}}
	if !slices.Equal(health.Voters, want) || len(health.UnderReplicated) != 1 || len(health.Unavailable) != 0 {
		t.Fatalf("health = %+v", health)
	}
	if p := health.UnderReplicated[0]; p.Label != "t1/1" || !slices.Equal(p.Replicas, []int{1, 2}) || !slices.Equal(p.ISR, []int{1}) {
		t.Fatalf("partition = %+v", p)
	}
	nodes := kafkaNodeHosts{Controllers: map[int]string{1: "k-1", 2: "k-2", 3: "k-3"}, Brokers: map[int]string{1: "k-1", 2: "k-2"}}
	if problems := health.problems(nodes); !slices.Equal(problems, []serviceProblem{
		{Host: "k-3", Detail: "controller 3 on k-3 is not in the quorum (2 of 3 controllers are)"},
		{Host: "k-2", Detail: "1 under-replicated partition(s) (t1/1), out of sync only on k-2"},
	}) {
		t.Fatalf("problems = %v", problems)
	}
	// An empty in-sync replica list is followed directly by the next label.
	if p, ok := parseKafkaPartition("Topic: t1\tPartition: 2\tLeader: none\tReplicas: 2\tIsr: \tElr: "); !ok || !slices.Equal(p.Replicas, []int{2}) || p.ISR != nil {
		t.Fatalf("leaderless partition = %+v", p)
	}
	if _, err := parseKafkaReleaseHealth("Error: connection refused"); err == nil {
		t.Fatal("output without a quorum table must not read as healthy")
	}
}
