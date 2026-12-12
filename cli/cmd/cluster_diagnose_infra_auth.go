package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

type infraAuthTarget struct {
	Host, Service, Unit string
}

type infraAuthObservation struct {
	Host      string `json:"host"`
	Service   string `json:"service"`
	Unit      string `json:"unit"`
	Refusals  *int64 `json:"refusal_messages"`
	Truncated bool   `json:"truncated"`
}

type infraAuthReport struct {
	Since                    string                 `json:"since"`
	Evidence                 string                 `json:"evidence"`
	UnauthenticatedSuccesses *int64                 `json:"unauthenticated_successes"`
	Observations             []infraAuthObservation `json:"observations"`
}

// Match the native service's own messages. Publish counts only, since logs may
// carry untrusted request fields and customer data.
var infraAuthPatterns = map[string]string{
	"kafka":      `saslauthenticationexception|failed authentication with|topicauthorizationexception|groupauthorizationexception|clusterauthorizationexception|is denied operation`,
	"clickhouse": `authentication_failed|password is incorrect, or there is no user with such name`,
	"keeper":     `authentication failed|failed to authenticate|noauth`,
	"vmauth":     `invalid auth token|missing auth token|cannot find auth|unauthorized request|invalid authorization`,
	"yugabyte":   `password authentication failed for user|peer authentication failed for user|no pg_hba.conf entry`,
}

func nativeInfraAuthTargets(manifest *inventory.Manifest) []infraAuthTarget {
	seen := make(map[infraAuthTarget]bool)
	add := func(host, service, unit string) {
		if _, ok := manifest.GetHost(host); ok {
			seen[infraAuthTarget{Host: host, Service: service, Unit: unit}] = true
		}
	}
	if kafka := manifest.Infrastructure.Kafka; kafka != nil && kafka.Enabled && !strings.EqualFold(kafka.Mode, "docker") {
		for _, region := range allKafkaClusters(manifest) {
			for _, broker := range region.Brokers {
				add(broker.Host, "kafka", "frameworks-kafka.service")
			}
		}
	}
	if clickhouse := manifest.Infrastructure.ClickHouse; clickhouse != nil && clickhouse.Enabled {
		for _, host := range clickhouse.AllHosts() {
			add(host, "clickhouse", "clickhouse-server.service")
			add(host, "keeper", "clickhouse-keeper.service")
		}
	}
	for _, database := range manifest.SQLDeployments() {
		if database.Config.IsYugabyte() {
			for _, node := range database.Config.Nodes {
				add(node.Host, "yugabyte", "yb-tserver.service")
			}
		}
	}
	for name, service := range manifest.Observability {
		if service.Enabled && serviceDeployMatches(name, service, "vmauth") {
			for _, host := range serviceHostNames(service) {
				add(host, "vmauth", "vmauth.service")
			}
		}
	}
	var out []infraAuthTarget
	for target := range seen {
		out = append(out, target)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Host == b.Host {
			return a.Service < b.Service
		}
		return a.Host < b.Host
	})
	return out
}

func infraAuthScript(target infraAuthTarget, since string) string {
	return fmt.Sprintf(`sample=$(journalctl -q -u %s --no-pager -o cat -n 1 2>/dev/null) || exit 1
[ -n "$sample" ] || exit 1
if ! logs=$(journalctl -q -u %s --since %s --no-pager -o cat -n 10000 2>/dev/null); then exit 1; fi
if [ -z "$logs" ]; then printf '0 0\n'; exit 0; fi
printf '%%s\n' "$logs" | awk -v pattern=%s 'tolower($0) ~ pattern {refused++} END {print refused+0, NR}'`,
		ssh.ShellQuote(target.Unit), ssh.ShellQuote(target.Unit), ssh.ShellQuote(since), ssh.ShellQuote(infraAuthPatterns[target.Service]))
}

func diagnoseInfraAuth(ctx context.Context, w io.Writer, manifest *inventory.Manifest, runnerFor func(inventory.Host) (ssh.Runner, error), since string, asJSON bool) error {
	report := infraAuthReport{Since: since, Evidence: "native service journals", Observations: []infraAuthObservation{}}
	if manifest.Type == "edge" {
		return fmt.Errorf("infra-auth requires a cluster manifest")
	}
	var readable int
	for _, target := range nativeInfraAuthTargets(manifest) {
		item := infraAuthObservation{Host: target.Host, Service: target.Service, Unit: target.Unit}
		host, _ := manifest.GetHost(target.Host)
		host.Name = firstNonEmpty(host.Name, target.Host)
		if runner, err := runnerFor(host); err == nil {
			result, err := runner.Run(ctx, infraAuthScript(target, since))
			if err == nil && result != nil && result.ExitCode == 0 {
				var refused, lines int64
				if fields, scanErr := fmt.Sscan(result.Stdout, &refused, &lines); scanErr == nil && fields == 2 && refused >= 0 && lines >= refused {
					item.Refusals, item.Truncated = &refused, lines >= 10000
					readable++
				}
			}
		}
		report.Observations = append(report.Observations, item)
	}
	if err := writeInfraAuth(w, report, asJSON); err != nil {
		return err
	}
	if readable == 0 {
		return fmt.Errorf("no native infrastructure authorization journals could be read")
	}
	return nil
}

func writeInfraAuth(w io.Writer, report infraAuthReport, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(report)
	}
	fmt.Fprintf(w, "Authentication refusal messages since %s\n", report.Since)
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "HOST\tSERVICE\tREFUSAL MESSAGES\tJOURNAL")
	for _, observation := range report.Observations {
		status, count := "unavailable", "-"
		if observation.Refusals != nil {
			status, count = "read", fmt.Sprint(*observation.Refusals)
			if observation.Truncated {
				status = "truncated"
			}
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", observation.Host, observation.Service, count, status)
	}
	fmt.Fprintln(table, "Unauthenticated successes: unknown")
	return table.Flush()
}
