#!/usr/bin/env bash
# Proves scripts/check-sql-row-comparisons.py fails on a row-value ordering
# comparison in a sqlc query file and in a Go SQL string, with the reason in its
# message, and passes the scalar form, function calls, equality and comments.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
checker="$repo/scripts/check-sql-row-comparisons.py"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

expect_fail() {
  local name=$1
  if python3 "$checker" "$work/$name" 2>"$work/err"; then
    echo "a row-value ordering comparison in $name passed the check" >&2
    exit 1
  fi
  grep -q "$name:$2: row-value ordering comparison; on a colocated Yugabyte database" "$work/err" || {
    echo "the check did not report $name:$2 with its reason:" >&2
    cat "$work/err" >&2
    exit 1
  }
}

cat >"$work/page.sql" <<'EOF'
-- name: ListPage :many
SELECT id FROM t
WHERE tenant_id = $1
  AND (created_at, id) > (sqlc.arg(after_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY created_at, id;
EOF
expect_fail page.sql 4

cat >"$work/desc.sql" <<'EOF'
SELECT 1 FROM t newer WHERE (newer.started_at,newer.id)<(c.started_at,c.id);
EOF
expect_fail desc.sql 1

cat >"$work/upsert.sql" <<'EOF'
INSERT INTO w AS w (k, a, b) VALUES ($1, $2, $3)
ON CONFLICT (k) DO UPDATE SET a = EXCLUDED.a
WHERE ROW(w.a, w.b) <=
      ROW(EXCLUDED.a, EXCLUDED.b);
EOF
expect_fail upsert.sql 3

cat >"$work/inline.go" <<'EOF'
package p

const listAfter = `SELECT id FROM t
WHERE tenant_id = $1
  AND (created_at, id) >= ($2::timestamp, $3::uuid)`
EOF
expect_fail inline.go 5

cat >"$work/sprintf.go" <<'EOF'
package p

import "fmt"

func cond(ts, id string) string { return fmt.Sprintf("(%s, %s) < ($%d, $%d)", ts, id, 1, 2) }
EOF
expect_fail sprintf.go 5

cat >"$work/clean.sql" <<'EOF'
-- A comment may show (a, b) > (x, y) as an example.
SELECT id FROM t
WHERE created_at >= sqlc.arg(after_at)::timestamptz
  AND (created_at > sqlc.arg(after_at)::timestamptz OR id > sqlc.arg(after_id)::uuid)
  AND COALESCE(a, b) > GREATEST(c, d)
  AND (a, b) = (c, d)
  AND (a, b) IN ((1, 2), (3, 4))
  AND note <> '(a, b) < (c, d)'
  AND (x + y) > (z - 1)
  AND tags @> ARRAY['a', 'b'];
EOF
cat >"$work/clean.go" <<'EOF'
package p

import "regexp"

// The check covers (a, b) < (c, d) in SQL strings, not in comments.
var code = regexp.MustCompile(`<Code>([A-Za-z0-9.]{1,64})</Code>`)

const page = `SELECT id FROM t WHERE created_at <= $1 AND (created_at < $1 OR id < $2)`
EOF
python3 "$checker" "$work/clean.sql" "$work/clean.go" >/dev/null

echo "check-sql-row-comparisons: fixtures behave"
