package database

import (
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// capabilityVersionFloor is the oldest platform release an operator CLI is
// pointed at; objects its migrations created exist on every supported
// platform, so a probe of them needs no IntroducedIn.
const capabilityVersionFloor = "v0.3.0"

var (
	migrationVersionDir = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	createRelation      = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:TABLE|(?:MATERIALIZED\s+)?VIEW|FUNCTION)\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z_][a-z0-9_]*\.[a-z_][a-z0-9_]*)`)
	alterTable          = regexp.MustCompile(`(?is)\bALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?([a-z_][a-z0-9_]*\.[a-z_][a-z0-9_]*)(.*)`)
	addColumn           = regexp.MustCompile(`(?i)\bADD\s+COLUMN\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z_][a-z0-9_]*)`)
	qualifiedName       = regexp.MustCompile(`(?i)\b([a-z_][a-z0-9_]*\.[a-z_][a-z0-9_]*)\b`)
	probeIdentifier     = regexp.MustCompile(`(?i)\b[a-z_][a-z0-9_]*\b`)
)

func parseMigrationVersion(v string) [3]int {
	var out [3]int
	for i, part := range strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3) {
		out[i], _ = strconv.Atoi(part)
	}
	return out
}

func migrationVersionLess(a, b string) bool {
	pa, pb := parseMigrationVersion(a), parseMigrationVersion(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

// migrationIntroductions maps each relation or function a versioned migration
// creates, and each table column one adds, to the earliest release whose
// migrations create it. A CREATE OR REPLACE in a later release keeps the
// earlier version.
func migrationIntroductions(t *testing.T, root fs.FS, dir string) (objects, columns map[string]string) {
	t.Helper()
	objects, columns = map[string]string{}, map[string]string{}
	record := func(m map[string]string, key, version string) {
		if prev, ok := m[key]; !ok || migrationVersionLess(version, prev) {
			m[key] = version
		}
	}
	err := fs.WalkDir(root, dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".sql") {
			return err
		}
		version := ""
		for _, part := range strings.Split(path, "/") {
			if migrationVersionDir.MatchString(part) {
				version = part
				break
			}
		}
		if version == "" {
			return fmt.Errorf("%s is not under a release directory", path)
		}
		body, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		for _, stmt := range strings.Split(string(body), ";") {
			for _, m := range createRelation.FindAllStringSubmatch(stmt, -1) {
				record(objects, strings.ToLower(m[1]), version)
			}
			if m := alterTable.FindStringSubmatch(stmt); m != nil {
				table := strings.ToLower(m[1])
				for _, c := range addColumn.FindAllStringSubmatch(m[2], -1) {
					record(columns, table+"."+strings.ToLower(c[1]), version)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return objects, columns
}

// requiredRelease is the newest release whose migrations create an object or
// column the probe names, so the probe cannot pass on an older platform.
func requiredRelease(probe string, objects, columns map[string]string) (string, string) {
	tables := map[string]bool{}
	required, because := "", ""
	raise := func(version, what string) {
		if required == "" || migrationVersionLess(required, version) {
			required, because = version, what
		}
	}
	for _, m := range qualifiedName.FindAllStringSubmatch(probe, -1) {
		name := strings.ToLower(m[1])
		tables[name] = true
		if v, ok := objects[name]; ok {
			raise(v, name)
		}
	}
	words := map[string]bool{}
	for _, w := range probeIdentifier.FindAllString(probe, -1) {
		words[strings.ToLower(w)] = true
	}
	for key, v := range columns {
		dot := strings.LastIndex(key, ".")
		if tables[key[:dot]] && words[key[dot+1:]] {
			raise(v, key)
		}
	}
	return required, because
}

// The scan must see columns added by ALTER TABLE in both engines, or the
// invariant below passes vacuously for column-level requirements.
func TestRequiredReleaseSeesAddedColumns(t *testing.T) {
	root := os.DirFS("sql")
	pgObjects, pgColumns := migrationIntroductions(t, root, "migrations")
	chObjects, chColumns := migrationIntroductions(t, root, "clickhouse/migrations")
	cases := []struct {
		probe            string
		objects, columns map[string]string
		want             string
	}{
		{"SELECT publisher_address FROM foghorn.ingest_sessions LIMIT 0", pgObjects, pgColumns, "v0.3.19"},
		{"SELECT referrer, user_agent FROM periscope.viewer_connection_events LIMIT 0", chObjects, chColumns, "v0.3.19"},
		{"SELECT i.public_id FROM lookout.platform_issues i LIMIT 0", pgObjects, pgColumns, "v0.3.19"},
	}
	for _, tc := range cases {
		if got, because := requiredRelease(tc.probe, tc.objects, tc.columns); got != tc.want {
			t.Errorf("requiredRelease(%q) = %q (%s), want %q", tc.probe, got, because, tc.want)
		}
	}
}

// A CLI of release N runs doctor against platforms of earlier releases during
// upgrades, and filters capabilities by IntroducedIn against the platform's
// release. A probe naming an object a later migration creates, without an
// IntroducedIn at or after that release, fails against every earlier platform
// even though nothing is wrong there.
func TestCapabilityIntroducedInCoversProbedMigrationObjects(t *testing.T) {
	root := os.DirFS("sql")
	pgObjects, pgColumns := migrationIntroductions(t, root, "migrations")
	chObjects, chColumns := migrationIntroductions(t, root, "clickhouse/migrations")
	var problems []string
	for _, service := range CapabilityServices() {
		for _, engine := range []Engine{EnginePostgres, EngineClickHouse} {
			objects, columns := pgObjects, pgColumns
			if engine == EngineClickHouse {
				objects, columns = chObjects, chColumns
			}
			for _, c := range CapabilitiesFor(service, engine) {
				required, because := requiredRelease(c.Probe, objects, columns)
				if required == "" || !migrationVersionLess(capabilityVersionFloor, required) {
					continue
				}
				if c.IntroducedIn == "" || migrationVersionLess(c.IntroducedIn, required) {
					problems = append(problems, fmt.Sprintf("%s %s capability %q probes %s created in %s but declares IntroducedIn %q", service, engine, c.Name, because, required, c.IntroducedIn))
				}
			}
		}
	}
	sort.Strings(problems)
	if len(problems) > 0 {
		t.Fatalf("capabilities without a covering IntroducedIn:\n%s", strings.Join(problems, "\n"))
	}
}
