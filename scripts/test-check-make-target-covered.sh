#!/usr/bin/env bash
# Proves scripts/check-make-target-covered.py passes a target whose work the
# gate stages already run, through prerequisites, variables and sub-makes, and
# fails one that gains a prerequisite or a recipe line of its own.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
checker="$repo/scripts/check-make-target-covered.py"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

write() {
  cat >"$work/Makefile" <<EOF
STAGES := gate-a+setup gate-b
CORE_PARTS := part-1 part-2
gate-a:
	\$(MAKE) --no-print-directory core
gate-b: lane
lane:
	@\$(MAKE) -j 2 -k \$(CORE_PARTS) FLAG=1
core: selection
	echo core
selection:
	echo selection
part-1:
	echo 1
part-2:
	echo 2
setup:
	echo setup
extra:
	echo extra
subset: selection core $1
	@\$(MAKE) --no-print-directory part-1
$2
EOF
}

write "" ""
python3 "$checker" -f "$work/Makefile" subset STAGES >/dev/null

write "extra" ""
if python3 "$checker" -f "$work/Makefile" subset STAGES 2>"$work/err"; then
  echo "an extra prerequisite passed the check" >&2
  exit 1
fi
grep -q 'depends on extra' "$work/err"

write "" "	echo own work"
if python3 "$checker" -f "$work/Makefile" subset STAGES 2>"$work/err"; then
  echo "a recipe line of the target's own passed the check" >&2
  exit 1
fi
grep -q 'runs `echo own work` itself' "$work/err"

python3 "$checker" -f "$repo/Makefile" verify-schema-migrations VERIFY_PREPUSH_STAGES
