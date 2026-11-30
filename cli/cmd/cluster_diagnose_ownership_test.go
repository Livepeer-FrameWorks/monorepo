package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/spf13/cobra"
)

const (
	ownershipTestSystem   = "10000000-0000-4000-8000-000000000001"
	ownershipTestCustomer = "20000000-0000-4000-8000-000000000002"
	ownershipTestOther    = "30000000-0000-4000-8000-000000000003"
)

func ownershipCodes(findings []ownershipFinding) []string {
	codes := []string{}
	for _, finding := range findings {
		codes = append(codes, finding.Severity+":"+finding.Code)
	}
	return codes
}

// Every combination of official flag, class, private flag, owner and cluster
// type must give exactly the findings its settings call for.
func TestClassifyOwnershipClusterEveryCombination(t *testing.T) {
	for _, official := range []bool{false, true} {
		for _, class := range []string{"", "platform_official", "tenant_private", "third_party_marketplace"} {
			for _, private := range []bool{false, true} {
				for _, owner := range []string{"", ownershipTestSystem, ownershipTestCustomer} {
					for _, clusterType := range []string{"edge", "central"} {
						for _, active := range []bool{false, true} {
							cluster := ownershipCluster{ClusterID: "c1", Active: active, Type: clusterType, Class: class, Official: official, AllowPrivate: private, Owner: owner}
							name := fmt.Sprintf("official=%t class=%q private=%t owner=%q type=%s active=%t", official, class, private, owner, clusterType, active)
							t.Run(name, func(t *testing.T) {
								customerClass := class == "tenant_private" || class == "third_party_marketplace"
								conflict := official && customerClass || !official && class == "platform_official"
								who := "none"
								switch {
								case !private || owner == "" || official && customerClass:
								case customerClass:
									who = "owner_and_guests"
								default:
									who = "owner"
								}
								want := []string{}
								if conflict && private {
									want = append(want, "error:official_class_conflict")
								} else if conflict {
									want = append(want, "warning:official_class_conflict")
								}
								if private && who != "owner_and_guests" {
									want = append(want, "warning:private_sources_limited")
								}
								if clusterType == "edge" && class == "" {
									want = append(want, "warning:edge_without_class")
								}
								findings := classifyOwnershipCluster(cluster)
								if got := ownershipCodes(findings); !slices.Equal(got, want) {
									t.Errorf("findings = %v, want %v", got, want)
								}
								if got := privateSourceTenants(cluster); got != who {
									t.Errorf("private source tenants = %q, want %q", got, who)
								}
								rule := pullsource.Cluster{OwnerTenantID: owner, Class: class, PlatformOfficial: official, AllowPrivatePullSources: private}
								if got := who == "owner_and_guests"; got != rule.AllowsPrivateSources(ownershipTestOther) {
									t.Errorf("guest expectation %t differs from the shared rule", got)
								}
								for _, finding := range findings {
									if wantCommand := finding.Severity == ownershipError; wantCommand != (finding.Command != "") {
										t.Errorf("%s command = %q", finding.Code, finding.Command)
									}
								}
							})
						}
					}
				}
			}
		}
	}
}

func TestOwnershipClusterFindingText(t *testing.T) {
	limited := func(cluster ownershipCluster) string {
		for _, finding := range classifyOwnershipCluster(cluster) {
			if finding.Code == "private_sources_limited" {
				return finding.Message
			}
		}
		return ""
	}
	if got := limited(ownershipCluster{Type: "edge", Class: "tenant_private", AllowPrivate: true}); !strings.Contains(got, "no owner") || !strings.Contains(got, "no tenant") {
		t.Errorf("ownerless message = %q", got)
	}
	if got := limited(ownershipCluster{Type: "edge", Class: "platform_official", Official: true, AllowPrivate: true, Owner: ownershipTestSystem}); !strings.Contains(got, "only its owner") || strings.Contains(got, ownershipTestSystem) {
		t.Errorf("owner-only message = %q", got)
	}

	findings := classifyOwnershipCluster(ownershipCluster{ClusterID: "a'; reboot", Type: "edge", Class: "tenant_private", Official: true, AllowPrivate: true, Owner: ownershipTestCustomer})
	want := `frameworks admin clusters update --cluster-id 'a'\''; reboot' --allow-private-pull-sources=false`
	if len(findings) == 0 || findings[0].Command != want {
		t.Fatalf("command = %+v, want %s", findings, want)
	}
	if err := parseFrameworksInvocation(strings.Fields("frameworks admin clusters update --cluster-id c1 --allow-private-pull-sources=false")); err != nil {
		t.Fatalf("the printed command does not parse: %v", err)
	}
}

func TestClassifyOwnershipNodeReasons(t *testing.T) {
	clean := ownershipNode{NodeID: "n1", ClusterID: "c1", Owner: ownershipTestCustomer, Type: "edge", Status: "active",
		Origin: "runtime_enrolled", HasBinding: true, BindingTenant: ownershipTestCustomer, HasIdentityKey: true}
	cases := []struct {
		name   string
		change func(*ownershipNode)
		want   []string
	}{
		{"clean", func(*ownershipNode) {}, []string{}},
		{"gitops origin", func(n *ownershipNode) { n.Origin = "gitops_seed" }, []string{"enrollment_origin"}},
		{"adopted origin", func(n *ownershipNode) { n.Origin = "adopted_local" }, []string{"enrollment_origin"}},
		{"other binding tenant", func(n *ownershipNode) { n.BindingTenant = ownershipTestOther }, []string{"binding_tenant"}},
		{"system binding tenant", func(n *ownershipNode) { n.BindingTenant = ownershipTestSystem }, []string{"binding_tenant"}},
		{"binding without tenant", func(n *ownershipNode) { n.BindingTenant = "" }, []string{"binding_tenant"}},
		{"core node", func(n *ownershipNode) { n.Type = "core" }, []string{"infrastructure_node"}},
		{"unknown node type", func(n *ownershipNode) { n.Type = "" }, []string{"infrastructure_node"}},
		{"wireguard", func(n *ownershipNode) { n.HasWireGuard = true }, []string{"wireguard"}},
		{"no binding", func(n *ownershipNode) { n.HasBinding, n.BindingTenant, n.HasIdentityKey = false, "", false }, []string{"no_identity_binding"}},
		{"binding without key", func(n *ownershipNode) { n.HasIdentityKey = false }, []string{"no_identity_binding"}},
		{"offline without binding", func(n *ownershipNode) {
			n.Status, n.HasBinding, n.BindingTenant, n.HasIdentityKey = "offline", false, "", false
		}, []string{}},
		{"evicted other binding tenant", func(n *ownershipNode) { n.Status, n.BindingTenant = "evicted", ownershipTestOther }, []string{"binding_tenant"}},
		{"unowned cluster core node", func(n *ownershipNode) {
			n.Owner, n.Type, n.HasWireGuard, n.HasBinding, n.BindingTenant = "", "core", true, false, ""
		}, []string{}},
		{"unowned cluster binding", func(n *ownershipNode) { n.Owner = "" }, []string{"binding_tenant"}},
		{"core mesh node", func(n *ownershipNode) {
			n.Type, n.HasWireGuard, n.HasBinding, n.BindingTenant, n.HasIdentityKey = "core", true, false, "", false
		}, []string{"infrastructure_node", "wireguard"}},
		{"all reasons", func(n *ownershipNode) {
			n.Origin, n.BindingTenant, n.HasWireGuard, n.HasIdentityKey = "gitops_seed", ownershipTestOther, true, false
		}, []string{"enrollment_origin", "binding_tenant", "wireguard", "no_identity_binding"}},
		{"system cluster", func(n *ownershipNode) { n.Owner, n.Origin = ownershipTestSystem, "gitops_seed" }, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := clean
			tc.change(&node)
			got := []string{}
			for _, reason := range classifyOwnershipNode(node, ownershipTestSystem) {
				got = append(got, reason.Code)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("reasons = %v, want %v", got, tc.want)
			}
		})
	}
}

func ownershipTestLine(t *testing.T, prefix string, value map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return "\n######## database quartermaster\n?column?\n" + prefix + string(raw) + "\n(1 row)\n"
}

func ownershipTestCluster() map[string]any {
	return map[string]any{"cluster_id": "customer-edge", "active": true, "cluster_type": "edge", "cluster_class": "tenant_private",
		"deployment_model": "self-hosted", "is_platform_official": false, "allow_private_pull_sources": false, "owner": ownershipTestCustomer}
}

func ownershipTestNode() map[string]any {
	return map[string]any{"node_id": "edge-1", "cluster_id": "customer-edge", "cluster_active": true, "owner": ownershipTestCustomer,
		"node_type": "edge", "status": "active", "enrollment_origin": "runtime_enrolled", "has_wireguard": false,
		"has_binding": true, "binding_tenant": ownershipTestCustomer, "has_identity_key": true}
}

func ownershipTestClusters(t *testing.T, total int, rows ...map[string]any) string {
	return ownershipTestLine(t, ownershipClustersPrefix, map[string]any{"total": total, "rows": append([]map[string]any{}, rows...)})
}

func ownershipTestNodes(t *testing.T, system string, all, total int, rows ...map[string]any) string {
	return ownershipTestLine(t, ownershipNodesPrefix, map[string]any{"system_tenant": system, "all_nodes": all, "total": total, "rows": append([]map[string]any{}, rows...)})
}

// runOwnershipTest runs the command body on a scripted database answer.
func runOwnershipTest(t *testing.T, result *ssh.CommandResult, runErr error, jsonOutput bool) (string, error) {
	t.Helper()
	original := runPostExpandReportScriptFn
	t.Cleanup(func() { runPostExpandReportScriptFn = original })
	runPostExpandReportScriptFn = func(context.Context, *ssh.Pool, string, postgresSnapshotTarget, string) (*ssh.CommandResult, error) {
		return result, runErr
	}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	err := runOwnershipDiagnose(context.Background(), cmd, &resolvedCluster{Manifest: postExpandReportManifest()}, nil, jsonOutput)
	return out.String(), err
}

func TestOwnershipDiagnoseReadsCleanAnswer(t *testing.T) {
	stdout := ownershipTestClusters(t, 1, ownershipTestCluster()) + ownershipTestNodes(t, ownershipTestSystem, 4, 1, ownershipTestNode())
	text, err := runOwnershipTest(t, &ssh.CommandResult{Stdout: stdout}, nil, false)
	if err != nil {
		t.Fatalf("clean answer failed: %v\n%s", err, text)
	}
	for _, want := range []string{"Status: checked. Read 1 of 1, left out 0.", "owner=20000000 (customer)", "Nodes in all clusters: 4",
		"Status: not_checked.", "0 error(s), 0 warning(s), 0 check(s) that could not finish. Saved pull sources were not checked."} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "OK") || strings.Contains(text, ownershipTestCustomer) || strings.Contains(text, ownershipTestSystem) {
		t.Errorf("output calls the result OK or prints a full tenant ID:\n%s", text)
	}
}

func TestOwnershipDiagnoseWarningsPassAndErrorsFail(t *testing.T) {
	node, gone := ownershipTestNode(), ownershipTestNode()
	node["enrollment_origin"] = "gitops_seed"
	gone["node_id"], gone["status"], gone["binding_tenant"] = "edge-gone", "evicted", ownershipTestOther
	nodes := ownershipTestNodes(t, ownershipTestSystem, 2, 2, node, gone)

	raw, err := runOwnershipTest(t, &ssh.CommandResult{Stdout: ownershipTestClusters(t, 1, ownershipTestCluster()) + nodes}, nil, true)
	if err != nil {
		t.Fatalf("a node to review failed the command: %v", err)
	}
	var report ownershipReport
	if err = json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if report.Warnings != 1 || report.Errors != 0 || len(report.Nodes.Review) != 1 || len(report.Nodes.RetiredOrEvicted) != 1 ||
		report.Nodes.RetiredOrEvicted[0].Facts.NodeID != "edge-gone" || report.PullSources.Status != ownershipNotChecked {
		t.Fatalf("report = %+v", report)
	}
	if strings.Contains(raw, ownershipTestCustomer) || strings.Contains(raw, ownershipTestOther) || strings.Contains(raw, ownershipTestSystem) {
		t.Fatalf("JSON prints a full tenant ID:\n%s", raw)
	}

	cluster := ownershipTestCluster()
	cluster["is_platform_official"], cluster["allow_private_pull_sources"], cluster["active"] = true, true, false
	text, err := runOwnershipTest(t, &ssh.CommandResult{Stdout: ownershipTestClusters(t, 1, cluster) + nodes}, nil, false)
	if err == nil || !strings.Contains(text, "[ERROR] customer-edge official_class_conflict") ||
		!strings.Contains(text, "--cluster-id 'customer-edge' --allow-private-pull-sources=false") || !strings.Contains(text, "active=false") {
		t.Fatalf("err = %v, output:\n%s", err, text)
	}
}

// No answer short of a complete one may pass.
func TestOwnershipDiagnoseNeverPassesWithoutACompleteAnswer(t *testing.T) {
	clusters := ownershipTestClusters(t, 1, ownershipTestCluster())
	nodes := ownershipTestNodes(t, ownershipTestSystem, 4, 1, ownershipTestNode())
	failed := func(message string) string {
		return "\n######## database quartermaster\npsql:<stdin>:3: " + message + "\n!! probe of database quartermaster failed (exit 3)\n"
	}
	clusterWithout, nodeWithout := ownershipTestCluster(), ownershipTestNode()
	delete(clusterWithout, "allow_private_pull_sources")
	nodeWithout["has_binding"] = nil

	cases := []struct {
		name   string
		result *ssh.CommandResult
		err    error
		want   string
	}{
		{"missing column in clusters", &ssh.CommandResult{ExitCode: 1, Stdout: failed(`ERROR:  column "cluster_class" does not exist`) + nodes}, errors.New("exit status 1"), `column "cluster_class" does not exist`},
		{"missing column in nodes", &ssh.CommandResult{ExitCode: 1, Stdout: clusters + failed(`ERROR:  column n.enrollment_origin does not exist`)}, errors.New("exit status 1"), "column n.enrollment_origin does not exist"},
		{"missing table", &ssh.CommandResult{ExitCode: 1, Stdout: clusters + failed(`ERROR:  relation "quartermaster.bootstrap_tenant_aliases" does not exist`)}, nil, "bootstrap_tenant_aliases"},
		{"statement timeout", &ssh.CommandResult{ExitCode: 1, Stdout: clusters + failed("ERROR:  canceling statement due to statement timeout")}, nil, "statement timeout"},
		{"error with an address", &ssh.CommandResult{ExitCode: 1, Stdout: clusters + failed("ERROR:  Timed out: call to 10.9.8.7:9100 and fd00:1::2 failed")}, nil, "call to <address>"},
		{"connection error", &ssh.CommandResult{ExitCode: 1, Stdout: clusters + failed(`could not connect to server at "10.9.8.7"`)}, nil, "exit 1"},
		{"command timeout", nil, fmt.Errorf("run on root@10.9.8.7: %w", context.DeadlineExceeded), "timed out"},
		{"ssh failure", nil, errors.New("dial 10.9.8.7:22"), "over SSH"},
		{"no result", nil, nil, "over SSH"},
		{"empty output", &ssh.CommandResult{}, nil, "returned no result"},
		{"only the first query ran", &ssh.CommandResult{Stdout: clusters}, nil, "returned no result"},
		{"complete output but failed script", &ssh.CommandResult{ExitCode: 1, Stdout: clusters + nodes}, nil, "exit 1"},
		{"cut off row", &ssh.CommandResult{Stdout: clusters[:strings.Index(clusters, "cluster_class")] + nodes}, nil, "could not be read"},
		{"cluster field missing", &ssh.CommandResult{Stdout: ownershipTestClusters(t, 1, clusterWithout) + nodes}, nil, `"allow_private_pull_sources"`},
		{"node field null", &ssh.CommandResult{Stdout: clusters + ownershipTestNodes(t, ownershipTestSystem, 1, 1, nodeWithout)}, nil, `"has_binding"`},
		{"node counts missing", &ssh.CommandResult{Stdout: clusters + ownershipTestLine(t, ownershipNodesPrefix, map[string]any{"total": 0, "rows": []any{}})}, nil, `"system_tenant"`},
		{"no clusters", &ssh.CommandResult{Stdout: ownershipTestClusters(t, 0) + nodes}, nil, "has no clusters"},
		{"no nodes at all", &ssh.CommandResult{Stdout: clusters + ownershipTestNodes(t, ownershipTestSystem, 0, 0)}, nil, "has no nodes"},
		{"no system tenant", &ssh.CommandResult{Stdout: clusters + ownershipTestNodes(t, "", 4, 0)}, nil, "system tenant could not be found"},
		{"rows missing below the limit", &ssh.CommandResult{Stdout: ownershipTestClusters(t, 2, ownershipTestCluster()) + nodes}, nil, "1 row(s) for a count of 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, err := runOwnershipTest(t, tc.result, tc.err, false)
			if err == nil {
				t.Errorf("command passed")
			}
			if !strings.Contains(text, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, text)
			}
			if strings.Contains(text, "0 check(s) that could not finish") {
				t.Errorf("output reports every check as finished:\n%s", text)
			}
			for _, address := range []string{"10.9.8.7", "fd00:1::2"} {
				if strings.Contains(text, address) || err != nil && strings.Contains(err.Error(), address) {
					t.Errorf("address %s was printed:\n%s\n%v", address, text, err)
				}
			}
		})
	}
}

func TestOwnershipDiagnoseReportsRowsLeftOut(t *testing.T) {
	clusterRows := make([]map[string]any, ownershipClusterLimit)
	for i := range clusterRows {
		clusterRows[i] = ownershipTestCluster()
	}
	nodeRows := make([]map[string]any, ownershipNodeLimit)
	for i := range nodeRows {
		nodeRows[i] = ownershipTestNode()
	}
	stdout := ownershipTestClusters(t, ownershipClusterLimit+3, clusterRows...) +
		ownershipTestNodes(t, ownershipTestSystem, ownershipNodeLimit+9, ownershipNodeLimit+7, nodeRows...)
	raw, err := runOwnershipTest(t, &ssh.CommandResult{Stdout: stdout}, nil, true)
	if err == nil {
		t.Fatal("a result with rows left out passed")
	}
	var report ownershipReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if report.Clusters.Status != ownershipIncomplete || report.Clusters.Omitted != 3 ||
		report.Nodes.Status != ownershipIncomplete || report.Nodes.Omitted != 7 || report.IncompleteChecks != 2 {
		t.Fatalf("clusters = %+v, nodes = %+v", report.Clusters.ownershipCheck, report.Nodes.ownershipCheck)
	}
}

// The queries may only read, and may not return keys, addresses or metadata.
func TestOwnershipQueriesOnlyReadAllowedColumns(t *testing.T) {
	for name, query := range map[string]string{"clusters": ownershipClustersSQL, "nodes": ownershipNodesSQL} {
		if !strings.HasPrefix(query, "BEGIN READ ONLY;\nSET LOCAL statement_timeout = '20s';\n") || !strings.HasSuffix(query, "COMMIT;") {
			t.Errorf("%s query is not a bounded read-only transaction:\n%s", name, query)
		}
		upper := strings.ToUpper(query)
		for _, word := range []string{"INSERT ", "UPDATE ", "DELETE ", "FOR SHARE", "FOR KEY", "LOCK ", "SECURITY DEFINER"} {
			if strings.Contains(upper, word) {
				t.Errorf("%s query contains %q", name, word)
			}
		}
		for _, column := range []string{"_sha256", "seen_ips", "attrs", "metadata", "internal_ip", "external_ip", "token"} {
			if strings.Contains(query, column) {
				t.Errorf("%s query reads %q", name, column)
			}
		}
	}
}
