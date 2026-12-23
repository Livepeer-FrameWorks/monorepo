#!/usr/bin/env bash
# Checks scripts/go-test-failures.sh against what `go test -v` really prints.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
bad=0
expect() { # expect <description> <yes|no> <text>: whether the report has the text
  local has=no
  grep -qF -- "$3" "$work/report" && has=yes
  if [ "$has" = "$2" ]; then echo "ok    $1"; else
    echo "FAIL  $1"
    sed 's/^/      /' "$work/report"
    bad=1
  fi
}
report() { # report <package>...
  (cd "$work" && go test -v "$@") >"$work/out" 2>&1 || true
  bash "$here/go-test-failures.sh" "$work/out" >"$work/report"
}

mkdir -p "$work"/{asserts,dies,broken,long}
printf 'module failures\n\ngo 1.21\n' >"$work/go.mod"
cat >"$work/asserts/a_test.go" <<'GO'
package asserts

import "testing"

func TestPasses(t *testing.T) { t.Log("a passing log line") }

func TestFails(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() { t.Log("output of the service") })
	t.Errorf("received %d of %d", 26, 31)
}

func TestParallelPasses(t *testing.T) {
	t.Parallel()
	t.Log("a parallel passing log line")
}

func TestTable(t *testing.T) {
	t.Run("good", func(t *testing.T) { t.Log("a passing case") })
	t.Run("bad", func(t *testing.T) { t.Error("the failing case") })
}
GO
printf 'package dies\n\nimport (\n\t"os"\n\t"testing"\n)\n\nfunc TestDies(t *testing.T) {\n\tos.Stdout.WriteString("last words\\n")\n\tos.Exit(3)\n}\n' >"$work/dies/a_test.go"
printf 'package broken\n\nimport "testing"\n\nfunc TestBroken(t *testing.T) { undefinedName() }\n' >"$work/broken/a_test.go"
printf 'package long\n\nimport "testing"\n\nfunc TestLong(t *testing.T) {\n\tfor i := 0; i < 400; i++ {\n\t\tt.Logf("line %%d.", i)\n\t}\n\tt.Error("at the end")\n}\n' >"$work/long/a_test.go"

report ./asserts
expect "a failed test shows its assertion" yes 'received 26 of 31'
expect "a failed test shows what its cleanup printed" yes 'output of the service'
expect "a failed subtest shows its assertion" yes 'the failing case'
expect "a passing test stays out" no 'passing log line'
expect "a passing subtest stays out" no 'a passing case'
expect "the failed package is named" yes $'FAIL\tfailures/asserts'
report ./dies
expect "a test the process died in shows its output" yes 'last words'
report ./broken
expect "a build failure shows the compiler error" yes 'undefined: undefinedName'
report ./long
expect "a long output keeps its end" yes 'at the end'
expect "a long output loses its start" no 'line 3.'
exit "$bad"
