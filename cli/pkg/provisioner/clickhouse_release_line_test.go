package provisioner

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	reCreateTable = regexp.MustCompile(`(?is)CREATE TABLE IF NOT EXISTS\s+([\w.]+)\s*\((.*)\)\s*ENGINE\s*=\s*(\w+)`)
	reIdentifier  = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	reLineComment = regexp.MustCompile(`--[^\n]*`)
	reClauseEnd   = regexp.MustCompile(`(?i)\b(PARTITION BY|ORDER BY|PRIMARY KEY|SAMPLE BY|TTL|SETTINGS|COMMENT)\b|$`)
)

// clause returns the expression of a table clause such as ORDER BY, up to the
// next clause keyword.
func clause(statement, keyword string) string {
	at := strings.Index(strings.ToUpper(statement), keyword)
	if at < 0 {
		return ""
	}
	rest := statement[at+len(keyword):]
	end := reClauseEnd.FindStringIndex(rest)
	return rest[:end[0]]
}

// aggregatingDimensions lists, per AggregatingMergeTree table, the columns that
// are neither in the sorting or partition key nor an aggregate state.
func aggregatingDimensions(sql string) map[string][]string {
	out := map[string][]string{}
	sql = reLineComment.ReplaceAllString(sql, "")
	for _, statement := range strings.Split(sql, ";") {
		match := reCreateTable.FindStringSubmatch(statement)
		if match == nil || !strings.HasSuffix(match[3], "AggregatingMergeTree") {
			continue
		}
		covered := map[string]bool{}
		for _, keyword := range []string{"ORDER BY", "PARTITION BY"} {
			for _, name := range reIdentifier.FindAllString(clause(statement, keyword), -1) {
				covered[name] = true
			}
		}
		for _, line := range strings.Split(match[2], "\n") {
			fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), ","))
			if len(fields) < 2 {
				continue
			}
			switch strings.ToUpper(fields[0]) {
			case "INDEX", "PROJECTION", "CONSTRAINT":
				continue
			}
			typ := strings.Join(fields[1:], " ")
			if strings.HasPrefix(typ, "SimpleAggregateFunction(") || strings.HasPrefix(typ, "AggregateFunction(") || covered[fields[0]] {
				continue
			}
			out[match[1]] = append(out[match[1]], fields[0])
		}
	}
	return out
}

// ClickHouse 26.7 refuses to create an AggregatingMergeTree table with a column
// outside the sorting key that is not an aggregate state, unless
// allow_dimensions_outside_sorting_key is set. The periscope baseline has such
// tables, so every server the platform runs sets it.
func TestClickHouseAllowsTheBaselineAggregatingDimensions(t *testing.T) {
	dimensions := aggregatingDimensions(readRepoFile(t, "pkg/database/sql/clickhouse/periscope.sql"))
	if len(dimensions) == 0 {
		t.Skip("no AggregatingMergeTree table keeps a column outside its sorting key")
	}
	tables := make([]string, 0, len(dimensions))
	for table, columns := range dimensions {
		tables = append(tables, table+"("+strings.Join(columns, ", ")+")")
	}
	sort.Strings(tables)

	const setting = "<allow_dimensions_outside_sorting_key>1</allow_dimensions_outside_sorting_key>"
	dev := readRepoFile(t, "infrastructure/clickhouse/config.xml")
	if !strings.Contains(dev, setting) {
		t.Errorf("infrastructure/clickhouse/config.xml (compose and the real-engine harnesses) lacks %s under merge_tree; ClickHouse 26.7+ refuses to create %s", setting, strings.Join(tables, "; "))
	}
	install := readRepoFile(t, clickhouseRoleDir+"tasks/install.yml")
	if !strings.Contains(install, "dest: /etc/clickhouse-server/config.d/merge-tree.xml\n") || !strings.Contains(install, setting) {
		t.Errorf("the clickhouse role does not render %s into config.d/merge-tree.xml; ClickHouse 26.7+ refuses to create %s", setting, strings.Join(tables, "; "))
	}
}

// The x86 packages target x86-64-v3 from 26.6 on, so the role refuses a CPU
// without AVX2 before it installs a binary that dies with SIGILL.
func TestClickHouseRoleRequiresX8664V3BeforeInstall(t *testing.T) {
	tasks := readRoleTasks(t, clickhouseInstallDebian)
	install, _ := clickhousePinnedInstall(t, tasks)
	check := taskIndex(tasks, func(task pinTask) bool {
		return task.Name == "ClickHouse | refuse a CPU without the x86-64-v3 instructions"
	})
	if check < 0 || check > install {
		t.Fatalf("install-debian.yml must refuse a CPU without x86-64-v3 before the pinned install (check=%d install=%d)", check, install)
	}
	vars, _ := tasks[check].Raw["vars"].(map[string]any)
	missing, _ := vars["frameworks_clickhouse_cpu_missing"].(string)
	for _, flag := range []string{"avx2", "bmi1", "bmi2", "f16c", "fma", "abm", "movbe"} {
		if !strings.Contains(missing, "'"+flag+"'") {
			t.Fatalf("CPU check does not require %s: %s", flag, missing)
		}
	}
}

func TestAggregatingDimensionsParser(t *testing.T) {
	got := aggregatingDimensions(`
CREATE TABLE IF NOT EXISTS ok (
    day Date,
    tenant_id UUID,
    hits SimpleAggregateFunction(sum, UInt64), -- measure; not a key
    INDEX idx tenant_id TYPE bloom_filter
) ENGINE = ReplicatedAggregatingMergeTree()
PARTITION BY toYYYYMM(day)
ORDER BY tenant_id;

CREATE TABLE IF NOT EXISTS bad (
    tenant_id UUID,
    region LowCardinality(String),
    state AggregateFunction(uniq, String)
) ENGINE = AggregatingMergeTree
ORDER BY (tenant_id)
TTL day + INTERVAL 1 DAY;

CREATE TABLE IF NOT EXISTS plain (
    tenant_id UUID,
    region String
) ENGINE = ReplicatedMergeTree()
ORDER BY tenant_id;
`)
	if len(got) != 1 || strings.Join(got["bad"], ",") != "region" {
		t.Fatalf("aggregatingDimensions = %v, want only bad: [region]", got)
	}
}
