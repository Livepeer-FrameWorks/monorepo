#!/usr/bin/env bash
# Runs the unit tests of every Go package a change can affect
# (scripts/affected-go-packages.py), module by module through
# scripts/go-test-module.sh, so the test cache and the uncached subprocess
# packages behave as in make test.
#
# usage: test-affected.sh [BASE]   (default: merge base with master)
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
base_args=()
if [[ -n "${1:-}" ]]; then
  base_args=(--base "$1")
fi

selection=$(python3 "$repo/scripts/affected-go-packages.py" --repo "$repo" ${base_args[@]+"${base_args[@]}"})
if [[ -z "$selection" ]]; then
  echo "No Go package is affected by the change."
  exit 0
fi

modules=$(printf '%s\n' "$selection" | awk '{ print $1 }' | sort -u)
count=$(printf '%s\n' "$selection" | wc -l | tr -d ' ')
echo "Testing $count affected packages in $(printf '%s\n' "$modules" | wc -l | tr -d ' ') modules."

failed=()
for module in $modules; do
  packages=()
  while read -r mod dir; do
    [[ "$mod" == "$module" ]] || continue
    if [[ "$dir" == "$module" ]]; then
      packages+=(.)
    else
      packages+=("./${dir#"$module"/}")
    fi
  done <<<"$selection"
  echo "==> $module (${#packages[@]} packages)"
  "$repo/scripts/go-test-module.sh" "$repo/$module" "${packages[@]}" || failed+=("$module")
done

if (( ${#failed[@]} > 0 )); then
  echo "✗ Affected tests failed in: ${failed[*]}"
  exit 1
fi
echo "✓ Affected tests passed"
