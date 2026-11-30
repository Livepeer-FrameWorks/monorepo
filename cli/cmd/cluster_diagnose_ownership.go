package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/bootstrap"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/lib/pq"
	"github.com/spf13/cobra"
)

const (
	ownershipClusterLimit = 2000
	ownershipNodeLimit    = 5000

	ownershipClustersPrefix = "ownership_clusters="
	ownershipNodesPrefix    = "ownership_nodes="

	// ownershipGuestTenant stands for any tenant that is not a cluster's owner.
	ownershipGuestTenant = "guest"

	ownershipError   = "error"
	ownershipWarning = "warning"

	ownershipChecked    = "checked"
	ownershipIncomplete = "incomplete"
	ownershipFailed     = "failed"
	ownershipNotChecked = "not_checked"

	ownershipPullSourcesDetail = "Saved source addresses are encrypted in Commodore, and it has no report that counts them by class."
)

// Each query is one statement, so its counts and rows come from the same
// snapshot. Columns are named directly so that a missing one fails the query
// instead of reading as empty.
var ownershipClustersSQL = `BEGIN READ ONLY;
SET LOCAL statement_timeout = '20s';
SELECT '` + ownershipClustersPrefix + `' || json_build_object(
  'total', (SELECT count(*) FROM quartermaster.infrastructure_clusters),
  'rows', COALESCE((SELECT json_agg(row_to_json(listed)) FROM (
    SELECT cluster_id, COALESCE(is_active, false) AS active, cluster_type,
           COALESCE(cluster_class, '') AS cluster_class,
           COALESCE(deployment_model, '') AS deployment_model,
           COALESCE(is_platform_official, false) AS is_platform_official,
           allow_private_pull_sources,
           COALESCE(owner_tenant_id::text, '') AS owner
    FROM quartermaster.infrastructure_clusters
    ORDER BY cluster_id
    LIMIT ` + strconv.Itoa(ownershipClusterLimit) + `
  ) listed), '[]'::json))::text;
COMMIT;`

// The system tenant is found by its alias, as Quartermaster's
// ResolveTenantAliases does. Without it no node is selected. Keys and
// addresses are reduced to booleans in the database and never leave it.
var ownershipNodesSQL = `BEGIN READ ONLY;
SET LOCAL statement_timeout = '20s';
WITH system_tenant AS (
  SELECT tenant_id FROM quartermaster.bootstrap_tenant_aliases
  WHERE alias = ` + pq.QuoteLiteral(bootstrap.SystemTenantAlias) + `
), candidates AS (
  SELECT n.node_id, n.cluster_id, COALESCE(c.is_active, false) AS cluster_active,
         COALESCE(c.owner_tenant_id::text, '') AS owner, n.node_type,
         COALESCE(n.status, '') AS status, n.enrollment_origin,
         (COALESCE(btrim(n.wireguard_public_key), '') <> '' OR n.wireguard_ip IS NOT NULL) AS has_wireguard,
         (f.id IS NOT NULL) AS has_binding,
         COALESCE(f.tenant_id::text, '') AS binding_tenant,
         (f.node_identity_public_key_ed25519 IS NOT NULL) AS has_identity_key
  FROM quartermaster.infrastructure_nodes n
  JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
  CROSS JOIN system_tenant s
  LEFT JOIN quartermaster.node_fingerprints f ON f.node_id = n.node_id
  WHERE c.owner_tenant_id IS DISTINCT FROM s.tenant_id
)
SELECT '` + ownershipNodesPrefix + `' || json_build_object(
  'system_tenant', COALESCE((SELECT tenant_id::text FROM system_tenant), ''),
  'all_nodes', (SELECT count(*) FROM quartermaster.infrastructure_nodes),
  'total', (SELECT count(*) FROM candidates),
  'rows', COALESCE((SELECT json_agg(row_to_json(listed)) FROM (
    SELECT * FROM candidates
    ORDER BY (status IN ('retired', 'evicted')), cluster_id, node_id
    LIMIT ` + strconv.Itoa(ownershipNodeLimit) + `
  ) listed), '[]'::json))::text;
COMMIT;`

// ownershipCluster holds a cluster's stored settings. Owner is the full tenant
// ID when read and a short one when reported.
type ownershipCluster struct {
	ClusterID       string `json:"cluster_id"`
	Active          bool   `json:"active"`
	Type            string `json:"cluster_type"`
	Class           string `json:"cluster_class"`
	DeploymentModel string `json:"deployment_model"`
	Official        bool   `json:"is_platform_official"`
	AllowPrivate    bool   `json:"allow_private_pull_sources"`
	Owner           string `json:"owner"`
}

// ownershipNode holds the stored facts a node is reviewed on. Tenant IDs are
// full when read and short when reported.
type ownershipNode struct {
	NodeID         string `json:"node_id"`
	ClusterID      string `json:"cluster_id"`
	ClusterActive  bool   `json:"cluster_active"`
	Owner          string `json:"owner"`
	Type           string `json:"node_type"`
	Status         string `json:"status"`
	Origin         string `json:"enrollment_origin"`
	HasWireGuard   bool   `json:"has_wireguard"`
	HasBinding     bool   `json:"has_binding"`
	BindingTenant  string `json:"binding_tenant"`
	HasIdentityKey bool   `json:"has_identity_key"`
}

type ownershipRows[T any] struct {
	Total        int
	AllNodes     int
	SystemTenant string
	Rows         []T
}

type ownershipFinding struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Command  string `json:"command,omitempty"`
}

type ownershipReason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ownershipClusterReport struct {
	Facts                ownershipCluster   `json:"facts"`
	OwnerKind            string             `json:"owner_kind"`
	PrivateSourceTenants string             `json:"private_source_tenants"`
	Findings             []ownershipFinding `json:"findings"`
}

type ownershipNodeReport struct {
	Facts   ownershipNode     `json:"facts"`
	Reasons []ownershipReason `json:"reasons"`
}

// ownershipCheck says how far a check got. Only "checked" means that every row
// was read.
type ownershipCheck struct {
	Status  string `json:"status"`
	Detail  string `json:"detail,omitempty"`
	Total   int    `json:"total"`
	Read    int    `json:"read"`
	Omitted int    `json:"omitted"`
}

type ownershipReport struct {
	SystemTenant string `json:"system_tenant"`
	Clusters     struct {
		ownershipCheck
		Items []ownershipClusterReport `json:"items"`
	} `json:"clusters"`
	Nodes struct {
		ownershipCheck
		AllNodes          int                   `json:"all_nodes"`
		Review            []ownershipNodeReport `json:"review"`
		RetiredOrEvicted  []ownershipNodeReport `json:"retired_or_evicted"`
		DoesNotProveOwner string                `json:"note"`
	} `json:"nodes"`
	PullSources struct {
		Status string `json:"status"`
		Detail string `json:"detail"`
	} `json:"pull_sources"`
	Errors           int `json:"errors"`
	Warnings         int `json:"warnings"`
	IncompleteChecks int `json:"incomplete_checks"`
}

func newClusterDiagnoseOwnershipCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ownership",
		Short: "Find unsafe cluster settings and nodes whose cluster needs review",
		Long: `Read every cluster and the nodes of clusters the system tenant does not own from
the Quartermaster database. Reports conflicting or incomplete cluster settings
and nodes whose cluster needs review. Saved pull sources are not checked.

The database queries are read-only and stop after 20 seconds each. Findings
marked as errors and checks that could not finish make the command fail.
Warnings, including nodes to review, do not.`,
		Example: `  frameworks cluster diagnose ownership --gitops-dir ../gitops --cluster production
  frameworks cluster diagnose ownership --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			pool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
			defer pool.Close()
			return runOwnershipDiagnose(ctx, cmd, rc, pool, output == "json")
		},
	}
}

func runOwnershipDiagnose(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, pool *ssh.Pool, jsonOutput bool) error {
	targets, err := postgresSnapshotTargets(rc)
	if err != nil {
		return fmt.Errorf("resolve database targets: %w", err)
	}
	index := slices.IndexFunc(targets, func(target postgresSnapshotTarget) bool {
		return slices.Contains(target.Databases, "quartermaster")
	})
	if index < 0 {
		return errors.New("manifest declares no Quartermaster database")
	}
	script := mediaAuthorityDatabaseScript(targets[index], []mediaAuthorityDatabaseProbe{
		{Database: "quartermaster", SQL: ownershipClustersSQL},
		{Database: "quartermaster", SQL: ownershipNodesSQL},
	})
	result, runErr := runPostExpandReportScriptFn(ctx, pool, stringFlag(cmd, "ssh-key").Value, targets[index], script)

	report := buildOwnershipReport(result, runErr)
	if jsonOutput {
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			return err
		}
	} else {
		printOwnershipReport(cmd.OutOrStdout(), report)
	}
	if report.Errors > 0 || report.IncompleteChecks > 0 {
		return fmt.Errorf("ownership diagnostics found %d error(s); %d check(s) could not finish", report.Errors, report.IncompleteChecks)
	}
	return nil
}

func buildOwnershipReport(result *ssh.CommandResult, runErr error) ownershipReport {
	stdout := ""
	if result != nil {
		stdout = result.Stdout
	}
	clusters, clustersErr := readOwnershipRows[ownershipCluster](stdout, 0, ownershipClustersPrefix, ownershipClusterLimit)
	nodes, nodesErr := readOwnershipRows[ownershipNode](stdout, 1, ownershipNodesPrefix, ownershipNodeLimit)
	// A failed script is explained by its own output where possible. When both
	// queries look complete, the failure is unexplained and neither is trusted.
	runFailed := runErr != nil || result == nil || result.ExitCode != 0
	if runFailed {
		reason := ownershipRunFailure(result, runErr)
		if clustersErr == nil && nodesErr == nil {
			clustersErr, nodesErr = reason, reason
		}
		if errors.Is(clustersErr, errOwnershipNoAnswer) {
			clustersErr = reason
		}
		if errors.Is(nodesErr, errOwnershipNoAnswer) {
			nodesErr = reason
		}
	}

	var report ownershipReport
	report.Clusters.Items = []ownershipClusterReport{}
	report.Nodes.Review = []ownershipNodeReport{}
	report.Nodes.RetiredOrEvicted = []ownershipNodeReport{}
	report.Nodes.DoesNotProveOwner = "A listed node needs review. The database can't show who runs a machine, and a node that isn't listed isn't proven safe."
	report.PullSources.Status = ownershipNotChecked
	report.PullSources.Detail = ownershipPullSourcesDetail

	systemTenant := ""
	if nodesErr == nil {
		systemTenant = nodes.SystemTenant
	}
	report.SystemTenant = shortTenantID(systemTenant)

	report.Clusters.ownershipCheck = ownershipCheckFor(clusters.Total, len(clusters.Rows), clustersErr)
	if clustersErr == nil {
		if clusters.Total == 0 {
			report.Clusters.Status, report.Clusters.Detail = ownershipIncomplete, "Quartermaster has no clusters; check that this is the right database"
		}
		for _, cluster := range clusters.Rows {
			item := ownershipClusterReport{
				Facts:                cluster,
				OwnerKind:            ownershipOwnerKind(cluster.Owner, systemTenant),
				PrivateSourceTenants: privateSourceTenants(cluster),
				Findings:             classifyOwnershipCluster(cluster),
			}
			item.Facts.Owner = shortTenantID(cluster.Owner)
			for _, finding := range item.Findings {
				if finding.Severity == ownershipError {
					report.Errors++
				} else {
					report.Warnings++
				}
			}
			report.Clusters.Items = append(report.Clusters.Items, item)
		}
	}

	report.Nodes.ownershipCheck = ownershipCheckFor(nodes.Total, len(nodes.Rows), nodesErr)
	if nodesErr == nil {
		report.Nodes.AllNodes = nodes.AllNodes
		switch {
		case systemTenant == "":
			report.Nodes.Status = ownershipFailed
			report.Nodes.Detail = fmt.Sprintf("the system tenant could not be found (no %q alias in Quartermaster), so no node was checked", bootstrap.SystemTenantAlias)
		case nodes.AllNodes == 0:
			report.Nodes.Status, report.Nodes.Detail = ownershipIncomplete, "Quartermaster has no nodes; check that this is the right database"
		}
		for _, node := range nodes.Rows {
			reasons := classifyOwnershipNode(node, systemTenant)
			if len(reasons) == 0 {
				continue
			}
			item := ownershipNodeReport{Facts: node, Reasons: reasons}
			item.Facts.Owner = shortTenantID(node.Owner)
			item.Facts.BindingTenant = shortTenantID(node.BindingTenant)
			if node.Status == quartermasterpb.NodeStatusRetired || node.Status == quartermasterpb.NodeStatusEvicted {
				report.Nodes.RetiredOrEvicted = append(report.Nodes.RetiredOrEvicted, item)
				continue
			}
			report.Nodes.Review = append(report.Nodes.Review, item)
			report.Warnings++
		}
	}
	for _, status := range []string{report.Clusters.Status, report.Nodes.Status} {
		if status != ownershipChecked {
			report.IncompleteChecks++
		}
	}
	return report
}

func ownershipCheckFor(total, read int, err error) ownershipCheck {
	if err != nil {
		return ownershipCheck{Status: ownershipFailed, Detail: err.Error()}
	}
	check := ownershipCheck{Status: ownershipChecked, Total: total, Read: read, Omitted: total - read}
	if check.Omitted > 0 {
		check.Status = ownershipIncomplete
		check.Detail = fmt.Sprintf("%d of %d rows were left out (limit %d) and not checked", check.Omitted, total, read)
	}
	return check
}

// privateSourceTenants names who may use private sources on a cluster, given
// access to it: "none", "owner" or "owner_and_guests".
func privateSourceTenants(c ownershipCluster) string {
	rule := pullsource.Cluster{
		ID: c.ClusterID, OwnerTenantID: c.Owner, Class: c.Class,
		PlatformOfficial: c.Official, AllowPrivatePullSources: c.AllowPrivate,
	}
	switch {
	case rule.AllowsPrivateSources(ownershipGuestTenant):
		return "owner_and_guests"
	case rule.AllowsPrivateSources(c.Owner):
		return "owner"
	default:
		return "none"
	}
}

func classifyOwnershipCluster(c ownershipCluster) []ownershipFinding {
	findings := []ownershipFinding{}
	class := strings.ToLower(strings.TrimSpace(c.Class))
	classIsOfficial := class == "platform_official"
	if class != "" && c.Official != classIsOfficial {
		finding := ownershipFinding{
			Severity: ownershipWarning, Code: "official_class_conflict",
			Message: fmt.Sprintf("is_platform_official is %t but the class is %s.", c.Official, ownershipText(c.Class)),
		}
		if c.AllowPrivate {
			finding.Severity = ownershipError
			finding.Message += " allow_private_pull_sources is on as well. If the cluster manifest also turns it on, turn it off there too, or the next bootstrap turns it back on."
			finding.Command = "frameworks admin clusters update --cluster-id " + ssh.ShellQuote(c.ClusterID) + " --allow-private-pull-sources=false"
		}
		findings = append(findings, finding)
	}
	if who := privateSourceTenants(c); c.AllowPrivate && who != "owner_and_guests" {
		subject := "The class doesn't let other tenants use private sources"
		switch {
		case c.Owner == "":
			subject = "The cluster has no owner"
		case who == "none":
			subject = "An official cluster can't have a customer class"
		}
		allowed := "no tenant may use private sources here"
		if who == "owner" {
			allowed = "only its owner, tenant " + shortTenantID(c.Owner) + ", may use private sources here, and only with access to the cluster"
		}
		findings = append(findings, ownershipFinding{
			Severity: ownershipWarning, Code: "private_sources_limited",
			Message: fmt.Sprintf("allow_private_pull_sources is on. %s, so under this CLI's rule %s.", subject, allowed),
		})
	}
	// Signed grants carry the stored class and not the official flag, so an
	// official cluster without a class is affected too.
	if strings.EqualFold(strings.TrimSpace(c.Type), models.ClusterTypeEdge) && class == "" {
		message := "This edge cluster has no class. Signed grants copy the stored class, whatever the official flag says. " +
			"For a tenant with owner access or an operator override, placement refuses all its signed grants, so it can stop working on every cluster. " +
			"Access from a platform tier, a marketplace subscription or a private invite is left out of the signed grants, so those tenants can't be placed here."
		if !c.Active {
			message += " The cluster is inactive, so this applies only if it is turned on."
		}
		findings = append(findings, ownershipFinding{Severity: ownershipWarning, Code: "edge_without_class", Message: message})
	}
	return findings
}

// classifyOwnershipNode returns why a node needs review. A node in a cluster
// the system tenant owns never does.
func classifyOwnershipNode(n ownershipNode, systemTenant string) []ownershipReason {
	reasons := []ownershipReason{}
	if n.Owner == systemTenant {
		return reasons
	}
	add := func(code, message string) {
		reasons = append(reasons, ownershipReason{Code: code, Message: message})
	}
	if n.Origin != "runtime_enrolled" {
		add("enrollment_origin", "enrollment origin is "+ownershipText(n.Origin)+", not runtime_enrolled")
	}
	if n.HasBinding && (n.BindingTenant == "" || n.BindingTenant != n.Owner) {
		add("binding_tenant", fmt.Sprintf("edge fingerprint binding belongs to tenant %s, but the cluster's owner is %s",
			ownershipText(shortTenantID(n.BindingTenant)), ownershipText(shortTenantID(n.Owner))))
	}
	if n.Owner != "" {
		if n.Type != models.NodeTypeEdge {
			add("infrastructure_node", "infrastructure node in a customer-owned cluster")
		}
		if n.HasWireGuard {
			add("wireguard", "has a WireGuard key or address in a customer-owned cluster")
		}
	}
	if n.Type == models.NodeTypeEdge && n.Status == quartermasterpb.NodeStatusActive && !n.HasIdentityKey {
		detail := "no fingerprint binding"
		if n.HasBinding {
			detail = "its fingerprint binding has no identity key"
		}
		add("no_identity_binding", "active edge without an identity binding: "+detail)
	}
	return reasons
}

var (
	errOwnershipNoAnswer = errors.New("the query returned no result")
	ownershipAddress     = regexp.MustCompile(`(?i)\b\d{1,3}(?:\.\d{1,3}){3}\b|(?:[0-9a-f]{0,4}:){2,}[0-9a-f]{0,4}`)
)

// readOwnershipRows reads the result of the query at index from the script's
// output. Anything but a complete answer is an error.
func readOwnershipRows[T any](stdout string, index int, prefix string, limit int) (ownershipRows[T], error) {
	var out ownershipRows[T]
	// mediaAuthorityDatabaseScript starts each query's output with this line.
	// JSON escapes line breaks, so stored values can't imitate it.
	sections := strings.Split("\n"+stdout, "\n######## database ")[1:]
	if index >= len(sections) {
		return out, errOwnershipNoAnswer
	}
	raw := ""
	for _, line := range strings.Split(sections[index], "\n") {
		line = strings.TrimSpace(line)
		if value, ok := strings.CutPrefix(line, prefix); ok {
			raw = value
			continue
		}
		if _, message, ok := strings.Cut(line, "ERROR:"); ok {
			return out, fmt.Errorf("the query failed: %s", ownershipAddress.ReplaceAllString(strings.TrimSpace(message), "<address>"))
		}
		if strings.HasPrefix(line, "!! probe of database") {
			return out, errOwnershipNoAnswer
		}
	}
	if raw == "" {
		return out, errOwnershipNoAnswer
	}

	envelopeFields := []string{"total", "rows"}
	if prefix == ownershipNodesPrefix {
		envelopeFields = append(envelopeFields, "system_tenant", "all_nodes")
	}
	var envelope struct {
		Total        int               `json:"total"`
		AllNodes     int               `json:"all_nodes"`
		SystemTenant string            `json:"system_tenant"`
		Rows         []json.RawMessage `json:"rows"`
	}
	if err := decodeOwnershipJSON([]byte(raw), envelopeFields, &envelope); err != nil {
		return out, err
	}
	var zero T
	encoded, err := json.Marshal(zero)
	if err != nil {
		return out, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return out, err
	}
	rowFields := slices.Sorted(maps.Keys(fields))
	rows := make([]T, 0, len(envelope.Rows))
	for _, item := range envelope.Rows {
		var row T
		if err := decodeOwnershipJSON(item, rowFields, &row); err != nil {
			return out, err
		}
		rows = append(rows, row)
	}
	if len(rows) != min(envelope.Total, limit) {
		return out, fmt.Errorf("the result has %d row(s) for a count of %d", len(rows), envelope.Total)
	}
	return ownershipRows[T]{Total: envelope.Total, AllNodes: envelope.AllNodes, SystemTenant: envelope.SystemTenant, Rows: rows}, nil
}

// decodeOwnershipJSON refuses a missing or null field, which would otherwise
// read as false or empty and hide a finding.
func decodeOwnershipJSON(raw []byte, fields []string, into any) error {
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		return errors.New("the result could not be read: it is cut off or not valid JSON")
	}
	for _, field := range fields {
		if value, ok := present[field]; !ok || string(value) == "null" {
			return fmt.Errorf("the result has no value for %q", field)
		}
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return errors.New("the result could not be read: a value has the wrong type")
	}
	return nil
}

// ownershipRunFailure describes a failed run without the SSH or connection
// error text, which can hold addresses.
func ownershipRunFailure(result *ssh.CommandResult, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("the database host did not answer before the command timed out")
	case result == nil:
		return errors.New("could not run the queries on the database host over SSH")
	default:
		return fmt.Errorf("the queries failed on the database host (exit %d)", result.ExitCode)
	}
}

func ownershipOwnerKind(owner, systemTenant string) string {
	switch {
	case owner == "":
		return "none"
	case systemTenant == "":
		return "unknown"
	case owner == systemTenant:
		return "system"
	default:
		return "customer"
	}
}

func shortTenantID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ownershipText quotes a stored value that could change the terminal output.
func ownershipText(value string) string {
	if value == "" {
		return "-"
	}
	if strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) {
		return strconv.QuoteToASCII(value)
	}
	return value
}

func printOwnershipReport(w io.Writer, report ownershipReport) {
	ux.Heading(w, "Cluster and node ownership")
	fmt.Fprintf(w, "System tenant: %s\n", ownershipText(report.SystemTenant))

	fmt.Fprintln(w, "\nClusters (stored settings)")
	printOwnershipCheck(w, report.Clusters.ownershipCheck)
	for _, item := range report.Clusters.Items {
		c := item.Facts
		fmt.Fprintf(w, "  %s active=%t type=%s class=%s deployment=%s official=%t allow_private_pull_sources=%t owner=%s (%s)\n",
			ownershipText(c.ClusterID), c.Active, ownershipText(c.Type), ownershipText(c.Class), ownershipText(c.DeploymentModel),
			c.Official, c.AllowPrivate, ownershipText(c.Owner), item.OwnerKind)
	}

	fmt.Fprintln(w, "\nCluster findings")
	found := false
	for _, item := range report.Clusters.Items {
		for _, finding := range item.Findings {
			found = true
			fmt.Fprintf(w, "  [%s] %s %s: %s\n", strings.ToUpper(finding.Severity), ownershipText(item.Facts.ClusterID), finding.Code, finding.Message)
			if finding.Command != "" {
				fmt.Fprintf(w, "    Turn the flag off: %s\n", finding.Command)
			}
		}
	}
	if !found {
		fmt.Fprintf(w, "  None in the %d cluster(s) read.\n", report.Clusters.Read)
	}

	fmt.Fprintln(w, "\nNodes in clusters the system tenant doesn't own")
	printOwnershipCheck(w, report.Nodes.ownershipCheck)
	fmt.Fprintf(w, "  Nodes in all clusters: %d\n", report.Nodes.AllNodes)
	printOwnershipNodes(w, "Nodes to review", ownershipWarning, report.Nodes.Review)
	printOwnershipNodes(w, "Retired or evicted nodes, for reference", "info", report.Nodes.RetiredOrEvicted)
	fmt.Fprintf(w, "  %s\n", report.Nodes.DoesNotProveOwner)

	fmt.Fprintf(w, "\nSaved pull sources\n  Status: %s. %s\n", report.PullSources.Status, report.PullSources.Detail)
	fmt.Fprintf(w, "\nResult: %d error(s), %d warning(s), %d check(s) that could not finish. Saved pull sources were not checked.\n",
		report.Errors, report.Warnings, report.IncompleteChecks)
}

func printOwnershipCheck(w io.Writer, check ownershipCheck) {
	fmt.Fprintf(w, "  Status: %s. Read %d of %d, left out %d.\n", check.Status, check.Read, check.Total, check.Omitted)
	if check.Detail != "" {
		fmt.Fprintf(w, "  %s\n", check.Detail)
	}
}

func printOwnershipNodes(w io.Writer, title, level string, nodes []ownershipNodeReport) {
	fmt.Fprintf(w, "  %s: %d\n", title, len(nodes))
	for _, item := range nodes {
		n := item.Facts
		fmt.Fprintf(w, "  [%s] %s cluster=%s cluster_active=%t owner=%s type=%s status=%s origin=%s\n",
			strings.ToUpper(level), ownershipText(n.NodeID), ownershipText(n.ClusterID), n.ClusterActive, ownershipText(n.Owner),
			ownershipText(n.Type), ownershipText(n.Status), ownershipText(n.Origin))
		for _, reason := range item.Reasons {
			fmt.Fprintf(w, "    %s: %s\n", reason.Code, reason.Message)
		}
	}
}
