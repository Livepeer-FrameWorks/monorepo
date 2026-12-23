#!/usr/bin/env bash
# Prints why a `go test -v` run failed: what each failed test printed, then the
# FAIL lines of its package, and whatever follows a panic, a fatal error or a
# build failure. Without any of those it prints the end of the output.
#
# Usage: go-test-failures.sh <go test output>
#
# Each failed test shows its last FAILURE_LINES lines (default 150), because a
# test that starts a service can print its whole log.
set -euo pipefail

out=${1:?usage: go-test-failures.sh <go test output>}

found=$(awk -v max="${FAILURE_LINES:-150}" '
  function show(name,   i, first) {
    first = count[name] > max ? count[name] - max + 1 : 1
    if (first > 1) print "... " first - 1 " earlier lines of " name " left out"
    for (i = first; i <= count[name]; i++) print line[name, i]
    forget(name)
  }
  function forget(name,   i) {
    for (i = 1; i <= count[name]; i++) delete line[name, i]
    delete count[name]
  }
  # The output of a test follows the line that names it; "go test -v" names the
  # test again whenever another one printed in between.
  $1 == "===" && ($2 == "RUN" || $2 == "CONT" || $2 == "NAME" || $2 == "PAUSE") { current = $3; next }
  /^(panic:|fatal error:|# )/ { rest = 60 }
  $1 == "---" && ($2 == "FAIL:" || $2 == "PASS:" || $2 == "SKIP:") {
    if (ended != "" && ended != $3) finish()
    ended = $3; failed = ($2 == "FAIL:"); current = $3
  }
  /^(FAIL|ok)([ \t]|$)/ {
    close_package($1 == "FAIL")
    if ($1 == "FAIL") print
    next
  }
  current != "" { line[current, ++count[current]] = $0; next }
  rest > 0 { rest--; print }
  function finish() {
    if (ended != "") { if (failed) show(ended); else forget(ended) }
    ended = ""
  }
  # A test that neither passed nor failed was running when the process died.
  function close_package(broken) {
    finish()
    if (broken && current != "" && count[current]) show(current)
    current = ""; rest = 0
    split("", line); split("", count)
  }
  END { close_package(1) }
' "$out")

if [ -n "$found" ]; then
  printf '%s\n' "$found"
else
  tail -40 "$out"
fi
