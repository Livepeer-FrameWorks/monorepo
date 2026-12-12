package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

type kafkaDiagnosticReport struct {
	Since        string                  `json:"since"`
	Clusters     []kafkaDiagnosticRegion `json:"clusters"`
	MirrorMaker  *health.CheckResult     `json:"mirror_maker,omitempty"`
	FailedChecks int                     `json:"failed_checks"`
}

type kafkaDiagnosticRegion struct {
	Region        string                        `json:"region"`
	Broker        string                        `json:"broker"`
	Consumers     []kafkaConsumerPartition      `json:"consumer_partitions"`
	Authorization []kafkaBrokerAuthorizationLog `json:"authorization"`
	Quorum        *health.CheckResult           `json:"quorum,omitempty"`
	Errors        []string                      `json:"errors,omitempty"`
}

type kafkaConsumerPartition struct {
	Group     string `json:"group"`
	Topic     string `json:"topic"`
	Partition int    `json:"partition"`
	Committed *int64 `json:"committed_offset,omitempty"`
	End       *int64 `json:"log_end_offset,omitempty"`
	Lag       *int64 `json:"lag,omitempty"`
}

type kafkaBrokerAuthorizationLog struct {
	Host         string `json:"host"`
	Readable     bool   `json:"readable"`
	AuthRefusals int64  `json:"authentication_refusals"`
	ACLDenied    int64  `json:"acl_denial_logs"`
	Truncated    bool   `json:"truncated"`
}

func parseKafkaConsumerLag(body string) []kafkaConsumerPartition {
	var rows []kafkaConsumerPartition
	var header bool
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if fields[0] == "GROUP" && fields[1] == "TOPIC" && fields[2] == "PARTITION" && fields[5] == "LAG" {
			header = true
			continue
		}
		partition, err := strconv.Atoi(fields[2])
		if !header || err != nil || partition < 0 {
			continue
		}
		rows = append(rows, kafkaConsumerPartition{Group: fields[0], Topic: fields[1], Partition: partition,
			Committed: kafkaOptionalOffset(fields[3]), End: kafkaOptionalOffset(fields[4]), Lag: kafkaOptionalOffset(fields[5])})
	}
	return rows
}

func kafkaOptionalOffset(raw string) *int64 {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

func kafkaBrokerAuthorization(ctx context.Context, manifest *inventory.Manifest, name, mode, since string, runnerFor func(inventory.Host) (ssh.Runner, error)) kafkaBrokerAuthorizationLog {
	report := kafkaBrokerAuthorizationLog{Host: name}
	if strings.EqualFold(strings.TrimSpace(mode), "docker") {
		return report
	}
	host, ok := manifest.GetHost(name)
	if !ok {
		return report
	}
	runner, err := runnerFor(host)
	if err != nil {
		return report
	}
	// Count matching journal messages on the broker. The CLI receives only
	// the counts, so it needn't carry principals or request details.
	command := fmt.Sprintf(`sample=$(journalctl -q -u frameworks-kafka.service --no-pager -o cat -n 1 2>/dev/null) || exit 1
[ -n "$sample" ] || exit 1
if ! logs=$(journalctl -q -u frameworks-kafka.service --since %s --no-pager -o cat -n 10000 2>/dev/null); then exit 1; fi
printf '%%s\n' "$logs" | awk '{line=tolower($0); if (line ~ /saslauthenticationexception|failed authentication with/) auth++; if (line ~ /topicauthorizationexception|groupauthorizationexception|clusterauthorizationexception|is denied operation/) acl++} END {print auth+0, acl+0, NR}'`, ssh.ShellQuote(since))
	result, err := runner.Run(ctx, command)
	if err != nil || result == nil || result.ExitCode != 0 {
		return report
	}
	var lines int64
	if n, scanErr := fmt.Sscan(result.Stdout, &report.AuthRefusals, &report.ACLDenied, &lines); scanErr == nil && n == 3 {
		report.Readable, report.Truncated = true, lines >= 10000
	}
	return report
}
