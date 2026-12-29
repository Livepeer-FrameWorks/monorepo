//go:build schema_verify

package erasure

import (
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/google/uuid"
)

// seeder writes one row per table for one account, with values that no other
// row has, so that a value found later says which row and column it came from.
type seeder struct {
	t       *testing.T
	db      *Database
	catalog *catalog
	conn    *sql.DB
	tenant  string
	date    string // The date of every column a keep rule reads.
	limits  map[string]int
	checked map[string][]string // The columns of each check constraint.
	choices map[string][]string
	rows    map[string]map[string]string
	// erased maps every value written to a column that is deleted or
	// anonymised to that column.
	erased map[string]string
	world  *world
}

// world is what the seeders of one database share.
type world struct {
	n int
	// rows holds the rows of tables that belong to no account.
	rows map[string]map[string]string
}

var checkChoices = regexp.MustCompile(`\(?\(?(\w+)\)?(?:::text)?\)? = ANY \(\(?ARRAY\[([^\]]+)\]`)

func newSeeder(t *testing.T, conn *sql.DB, db *Database, tenant, date string, shared *world) *seeder {
	t.Helper()
	known, err := readCatalog(t.Context(), conn)
	if err != nil {
		t.Fatal(err)
	}
	s := &seeder{t: t, db: db, catalog: known, conn: conn, tenant: tenant, date: date, world: shared,
		limits: map[string]int{}, checked: map[string][]string{}, choices: map[string][]string{}, rows: map[string]map[string]string{}, erased: map[string]string{}}
	err = eachRow(t.Context(), conn, `SELECT table_schema || '.' || table_name || '.' || column_name, character_maximum_length FROM information_schema.columns WHERE character_maximum_length IS NOT NULL`, func(rows *sql.Rows) error {
		var column string
		var limit int
		defer func() { s.limits[column] = limit }()
		return rows.Scan(&column, &limit)
	})
	if err != nil {
		t.Fatal(err)
	}
	err = eachRow(t.Context(), conn, `SELECT conrelid::regclass::text, pg_get_constraintdef(oid) FROM pg_constraint WHERE contype = 'c' AND conrelid <> 0 ORDER BY oid`, func(rows *sql.Rows) error {
		var table, definition string
		if scanErr := rows.Scan(&table, &definition); scanErr != nil {
			return scanErr
		}
		for _, match := range checkChoices.FindAllStringSubmatch(definition, -1) {
			if s.choices[table+"."+match[1]] == nil {
				s.choices[table+"."+match[1]] = regexp.MustCompile(`'([^']*)'`).FindAllString(match[2], -1)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = eachRow(t.Context(), conn, `SELECT k.conrelid::regclass::text || '.' || k.conname, a.attname FROM pg_constraint k JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = ANY (k.conkey) WHERE k.contype = 'c' AND (a.atthasdef OR NOT a.attnotnull)`, func(rows *sql.Rows) error {
		var constraint, column string
		scanErr := rows.Scan(&constraint, &column)
		s.checked[constraint] = append(s.checked[constraint], column)
		return scanErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *seeder) value(table, column string) string {
	s.world.n++
	n := s.world.n
	kind := s.catalog.columns[table][column].name
	if choices := s.choices[table+"."+column]; len(choices) > 0 && !strings.Contains(kind, "[]") {
		return choices[0]
	}
	switch kind {
	case "uuid":
		return "'" + uuid.NewString() + "'"
	case "text", "character varying", "citext", "character":
		text := fmt.Sprintf("m%07dx", n)
		if limit := s.limits[table+"."+column]; limit > 0 && limit < len(text) {
			text = fmt.Sprint(n)[:min(limit, len(fmt.Sprint(n)))]
		}
		return "'" + text + "'"
	case "jsonb", "json":
		return fmt.Sprintf(`'{"seed": "m%07dx"}'`, n)
	case "boolean":
		return "true"
	case "bytea":
		return fmt.Sprintf(`'m%07dx'::bytea`, n)
	case "text[]", "character varying[]":
		return fmt.Sprintf(`ARRAY['m%07dx']`, n)
	case "uuid[]":
		return "ARRAY['" + uuid.NewString() + "']::uuid[]"
	case "bigint[]", "integer[]", "smallint[]":
		return fmt.Sprintf("ARRAY[%d]::%s", n%30000, kind)
	case "inet", "cidr":
		return fmt.Sprintf("'10.%d.%d.%d'", n>>16&255, n>>8&255, n&255)
	case "date":
		return "current_date - 1"
	case "tsvector":
		return fmt.Sprintf("to_tsvector('m%07dx')", n)
	case "vector":
		return "NULL"
	}
	if strings.HasPrefix(kind, "timestamp") {
		return "now() - interval '1 day'"
	}
	if strings.HasSuffix(kind, "[]") {
		return "NULL"
	}
	if slices.Contains(s.catalog.keys[table], column) {
		return fmt.Sprint(n)
	}
	return "1"
}

// render fills a template such as live_stream:{id} from the values of a row.
func render(template string, row map[string]string) string {
	if !strings.Contains(template, "{") {
		return row[template]
	}
	for _, column := range templateColumns(template) {
		template = strings.ReplaceAll(template, "{"+column+"}", strings.Trim(row[column], "'"))
	}
	return "'" + template + "'"
}

func (s *seeder) seed(table string, overrides map[string]string) {
	s.t.Helper()
	entry := s.db.Tables[table]
	if len(entry.Tenant) == 0 && s.world.rows[table] != nil {
		s.rows[table] = s.world.rows[table]
	}
	if s.rows[table] != nil {
		return
	}
	row := map[string]string{}
	s.rows[table] = row
	if len(entry.Tenant) == 0 {
		s.world.rows[table] = row
	}
	fixed := map[string]string{}
	for i, path := range entry.Tenant {
		if i > 0 && path.Column == "" {
			continue
		}
		for column, text := range path.Where {
			fixed[column] = "'" + text + "'"
		}
		switch {
		case path.Column != "":
			fixed[path.Column] = "'" + s.tenant + "'"
		case path.Table != "":
			s.seed(path.Table, nil)
			for own, theirs := range path.Match {
				value := render(theirs, s.rows[path.Table])
				if !strings.Contains(own, "{") {
					fixed[own] = value
					continue
				}
				// Two columns joined by a colon, such as {kind}:{id}.
				parts := strings.SplitN(strings.Trim(value, "'"), ":", 2)
				for j, column := range templateColumns(own) {
					fixed[column] = "'" + parts[min(j, len(parts)-1)] + "'"
				}
			}
		default:
			for column, prefixes := range path.Prefix {
				fixed[column] = "'" + strings.ReplaceAll(prefixes[0], tenantPlaceholder, s.tenant) + "x'"
			}
		}
	}
	for target, references := range s.catalog.references {
		for _, reference := range references {
			if reference.From != table || target == table {
				continue
			}
			s.seed(target, nil)
			for own, theirs := range reference.Match {
				if s.rows[target][theirs] != "" {
					fixed[own] = s.rows[target][theirs]
				}
			}
		}
	}
	for column, value := range seedOverrides[table] {
		fixed[column] = value
	}
	for column, value := range overrides {
		fixed[column] = value
	}
	for _, column := range entry.ColumnNames() {
		value, given := fixed[column]
		dated := entry.Keep != nil && entry.Keep.Until == column
		for _, sources := range s.db.Dates {
			dated = dated || slices.Contains(sources, table+"."+column)
		}
		switch {
		case dated:
			value = s.date
			fixed[column] = value
		case entry.Expires != nil && entry.Expires.From == column:
			value = "now()"
		case !given:
			value = s.value(table, column)
		}
		row[column] = value
	}
	for {
		err := s.insert(table, row)
		if err == nil {
			break
		}
		// A row that breaks a check of its table is written with the columns of
		// that check at their defaults.
		match := regexp.MustCompile(`check constraint "(\w+)"`).FindStringSubmatch(err.Error())
		changed := false
		if match != nil {
			for _, column := range s.checked[table+"."+match[1]] {
				if _, given := fixed[column]; !given && row[column] != "DEFAULT" {
					row[column], changed = "DEFAULT", true
				}
			}
		}
		if !changed {
			definition := ""
			if match != nil {
				_ = s.conn.QueryRowContext(s.t.Context(), "SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $1", match[1]).Scan(&definition)
			}
			s.t.Errorf("seed %s: %v %s", table, err, definition)
			return
		}
	}
	for _, column := range entry.ColumnNames() {
		rule := entry.Columns.Rules[column]
		if _, given := fixed[column]; given && seedOverrides[table][column] == "" || rule != RuleDelete && rule != RuleAnonymise {
			continue
		}
		if rule == RuleAnonymise && row[column] == "DEFAULT" {
			s.t.Logf("%s.%s is not covered: its seeded value breaks a check", table, column)
		}
		if seed := regexp.MustCompile(`m\d{7}x|[0-9a-f]{8}-[0-9a-f-]{27}`).FindString(row[column]); seed != "" {
			s.erased[seed] = table + "." + column
		}
	}
}

func (s *seeder) insert(table string, row map[string]string) error {
	var columns, values []string
	for _, column := range sortedKeys(row) {
		if row[column] != "DEFAULT" {
			columns, values = append(columns, column), append(values, row[column])
		}
	}
	_, err := s.conn.ExecContext(s.t.Context(), fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(columns, ", "), strings.Join(values, ", ")))
	return err
}

func (s *seeder) seedAll() {
	s.t.Helper()
	for _, name := range s.db.TableNames() {
		if len(s.db.Tables[name].Tenant) > 0 {
			s.seed(name, nil)
		}
	}
}

// dump reads every row of every table as text.
func dump(t *testing.T, conn *sql.DB, db *Database) map[string][]string {
	t.Helper()
	rows := map[string][]string{}
	for _, name := range db.TableNames() {
		err := eachRow(t.Context(), conn, "SELECT r::text FROM "+name+" AS r ORDER BY 1", func(found *sql.Rows) error {
			var text string
			err := found.Scan(&text)
			rows[name] = append(rows[name], text)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return rows
}

func postgresDatabases(t *testing.T) []string {
	t.Helper()
	names, err := Databases()
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(names, func(name string) bool { return name == ClickHouseDatabase })
}

func openRegistered(t *testing.T, name string) (*sql.DB, *Database) {
	t.Helper()
	db, err := Load(name)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := dbsql.Content.ReadFile("schema/" + name + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	return openPostgres(t, "erase_"+name, string(baseline)), db
}

// quietly runs seed with triggers off, so the rows are exactly the seeded ones.
// The setting needs a superuser and one connection, and ends with the call.
func quietly(t *testing.T, conn *sql.DB, seed func()) {
	t.Helper()
	conn.SetMaxOpenConns(1)
	for _, statement := range []string{"SET session_replication_role = replica", "SET session_replication_role = origin"} {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(statement, "replica") {
			seed()
		}
	}
	conn.SetMaxOpenConns(4)
}

func eraseUntilDone(t *testing.T, conn *sql.DB, db *Database, tenant string) Result {
	t.Helper()
	var result Result
	for range 10 {
		var err error
		if result, err = Erase(t.Context(), conn, db, Request{ID: uuid.NewString(), TenantID: tenant}); err != nil {
			t.Fatal(err)
		}
		if result.Done() {
			break
		}
	}
	for _, count := range result.Counts {
		if count.Remaining() > 0 {
			t.Errorf("%s still holds rows to erase: %+v", count.Table, count)
		}
	}
	if !result.Done() {
		t.Fatal("the account is not erased")
	}
	return result
}

// Every table of every database holds one row of each account. Erasing one
// leaves the rows of the other byte for byte, and none of the values that are
// deleted or anonymised anywhere.
func TestEraseLeavesNothingAndTouchesNoOtherAccount_RealPG(t *testing.T) {
	for _, name := range postgresDatabases(t) {
		for label, date := range map[string]string{"while documents are kept": "now() + interval '10 days'", "after their date": "now() - interval '10 days'"} {
			t.Run(name+" "+label, func(t *testing.T) {
				conn, db := openRegistered(t, name)
				shared := &world{rows: map[string]map[string]string{}}
				other := newSeeder(t, conn, db, tenantB, "now() + interval '20 days'", shared)
				quietly(t, conn, other.seedAll)
				before := dump(t, conn, db)
				erased := newSeeder(t, conn, db, tenantA, date, shared)
				quietly(t, conn, erased.seedAll)
				if t.Failed() {
					return
				}
				kept := strings.Contains(date, "+")
				for _, count := range eraseUntilDone(t, conn, db, tenantA).Counts {
					want := int64(0)
					// A webhook names its account only by a value that is cleared.
					if count.Rule == RuleAnonymise && count.Table != "purser.webhook_events" || kept && (count.Rule == RuleKeep || count.Rule == RuleExpires) {
						want = 1
					}
					if count.Rows < want || want == 0 && count.Rows != 0 {
						t.Errorf("%s (%s) keeps %d rows of the account, want %d", count.Table, count.Rule, count.Rows, want)
					}
				}
				after := dump(t, conn, db)
				for table, rows := range before {
					if len(db.Tables[table].Tenant) == 0 {
						continue
					}
					for _, row := range rows {
						if !slices.Contains(after[table], row) {
							t.Errorf("%s: a row of the other account changed or is gone: %.200s", table, row)
						}
					}
				}
				for table, rows := range after {
					for _, row := range rows {
						for value, column := range erased.erased {
							if strings.Contains(row, value) {
								t.Errorf("%s still holds the value of %s: %.200s", table, column, row)
							}
						}
					}
				}
			})
		}
	}
}

// seedOverrides gives the values that a table's own checks ask for.
var seedOverrides = func() map[string]map[string]string {
	const digest, sum, tomorrow = "repeat('a', 64)", "decode(repeat('ab', 32), 'hex')", "now() + interval '1 day'"
	euros := map[string]string{
		"original_amount_cents": "1", "original_currency": "'EUR'", "eur_amount_cents": "1",
		"fx_units_per_eur": "1", "fx_source": "'identity'", "fx_reference_date": "current_date",
	}
	fence := map[string]string{"value": "4503599627370496"}
	return map[string]map[string]string{
		"bosun.webhook_notification_outbox":          {"kind": "'endpoint_disabled'"},
		"commodore.media_authority_versions":         {"issued_at": "now()", "refresh_after": "now()", "valid_until": tomorrow, "payload_sha256": sum},
		"commodore.media_placement_changes":          {"policy_digest": digest, "review_digest": digest, "request_sha256": sum},
		"commodore.media_placement_policies":         {"scope_kind": "'stream'"},
		"foghorn.artifact_node_copy_version_counter": fence,
		"foghorn.config_seed_apply_ack_outbox":       {"result_signature": sum},
		"foghorn.dvr_chapters":                       {"source_omitted_sequences": "'{}'", "end_ms": "2"},
		"foghorn.media_authorities":                  {"issued_at": "now()", "refresh_after": "now()", "valid_until": tomorrow, "payload_sha256": sum},
		"foghorn.media_object_authority_projection":  {"object_kind": "'live_stream'", "artifact_id": "NULL", "artifact_hash": "NULL", "artifact_kind": "NULL"},
		"foghorn.node_admissions":                    {"public_key_ed25519": sum, "fingerprint_sha256": "sha256(gen_random_uuid()::text::bytea)"},
		"foghorn.node_control_fence_counter":         fence,
		"foghorn.source_projection_revision_counter": fence,
		"foghorn.tenant_authority_grants":            {"subscription_status": "'active'"},
		"foghorn.thumbnail_claim_counter":            fence,
		"lookout.cluster_scopes":                     {"scope": "'tenant'"},
		"lookout.incidents":                          {"scope": "'tenant'"},
		"purser.automatic_topup_settings":            {"monthly_gross_limit_minor": "1000", "net_amount_minor": "1000"},
		"purser.billing_invoices": {
			"tax_status": "'no_supply'", "net_eur_cents": "0", "vat_eur_cents": "0", "gross_eur_cents": "0",
			"document_net_minor": "0", "document_vat_minor": "0", "document_gross_minor": "0",
			"tax_point_at": "now()", "tax_policy_version": "'1'", "tax_decision": "'{}'", "tax_summary": "'[]'",
		},
		"purser.billing_payments": euros,
		// The history that a trigger writes when a grant goes keeps the operator.
		"purser.subscription_operator_grants":          {"granted_by": "'operator'"},
		"purser.payment_reversals":                     euros,
		"purser.pending_topups":                        euros,
		"purser.x402_payment_quotes":                   euros,
		"purser.provider_billing_documents":            {"provider": "'stripe'", "gross_minor": "2"},
		"purser.provider_tax_assessments":              {"profile_sha256": digest},
		"purser.provider_tax_profiles":                 {"profile_sha256": digest},
		"purser.subscription_tier_upgrades":            {"old_period_end": tomorrow},
		"purser.x402_mutation_results":                 {"request_fingerprint": digest},
		"quartermaster.media_capacity_consent_changes": {"consent_digest": digest, "review_digest": digest, "request_sha256": sum},
		"skipper.skipper_knowledge":                    {"tsv": "DEFAULT"},
	}
}()
