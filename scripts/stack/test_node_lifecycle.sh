#!/usr/bin/env bash
# Checks scenario 09's own release selection and shared-page check against
# served fixtures, so they need no stack.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
# The name holds "-d" and "-u", which the stubs below must not take for options.
work=$(mktemp -d "${TMPDIR:-/tmp}/fw-node-lifecycle-dev-unit.XXXXXX")
server=""
trap '[ -z "$server" ] || kill "$server" 2>/dev/null; rm -rf "$work"' EXIT
scenario="$here/scenarios/09-node-lifecycle.sh"
failures=0
expect() { # expect <description> <command...>
  local what=$1
  shift
  if "$@"; then printf 'ok    %s\n' "$what"; else printf 'FAIL  %s\n' "$what"; failures=$((failures + 1)); fi
}

# ---- a gitops tree: v9.0.1 ships Mist v1.0.0, v9.0.2 and v9.0.3 ship v1.1.0 --
gitops="$work/gitops"
mkdir -p "$gitops/channels" "$gitops/releases" "$gitops/dist" "$work/update"
printf 'platform_version: v9.0.3\nmanifest: releases/v9.0.3.yaml\n' >"$gitops/channels/stable.yaml"
python3 - "$gitops" "$work/port" <<'PY' >/dev/null 2>&1 &
import functools, http.server, sys
handler = functools.partial(http.server.SimpleHTTPRequestHandler, directory=sys.argv[1])
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
with open(sys.argv[2], "w") as f:
    f.write(str(server.server_address[1]))
server.serve_forever()
PY
server=$!
for _ in $(seq 100); do [ -s "$work/port" ] && break; sleep 0.05; done
base="http://127.0.0.1:$(cat "$work/port")"
manifest() { # manifest <platform version> <mist tag> <source revision>
  local file="mistserver-linux-amd64-$2.tar.gz" sum
  printf 'mist %s' "$2" >"$gitops/dist/$file"
  sum=$(shasum -a 256 "$gitops/dist/$file" 2>/dev/null || sha256sum "$gitops/dist/$file")
  cat >"$gitops/releases/$1.yaml" <<YAML
platform_version: $1
external_dependencies:
  - name: mistserver
    release_tag: "$2"
    binaries:
      - name: mistserver-linux-amd64-$2.tar.gz
        url: $base/dist/$file
        checksum: sha256:${sum%% *}
    release_index: {"release_tag":"$2","source_revision":"$3"}
  - name: go-livepeer
    release_tag: "v7.7.7"
YAML
}
manifest v9.0.1 v1.0.0 1111111111111111111111111111111111111111
manifest v9.0.2 v1.1.0 2222222222222222222222222222222222222222
manifest v9.0.3 v1.1.0 2222222222222222222222222222222222222222
# v9.0.4 is declared but not released, so it has no manifest.
mkdir -p "$work/repo/cli/internal/releases"
printf 'releases:\n  - version: v9.0.1\n  - version: v9.0.2\n  - version: v9.0.3\n  - version: v9.0.4\n' \
  >"$work/repo/cli/internal/releases/catalog.yaml"

# stage <mist version of the build under test>: runs the release fixtures'
# release_stage_previous_mist, which the scenario stages with; prints the Mist
# it staged.
stage() (
  # Used by the function loaded through eval below.
  # shellcheck disable=SC2034,SC2329
  {
  RELEASE_DIR="$work/update" RELEASE_BASE="http://runner" STACK_GITOPS_URL=${GITOPS_URL:-$base} STACK_LIB_DIR=$here STACK_REPO="$work/repo"
  image_build=$1
  release_edge_arch() { echo amd64; }
  release_serve() { :; }
  release_image_mist_version() { echo "$image_build"; }
  sha256sum() { if command -v sha256sum >/dev/null; then command sha256sum "$@"; else shasum -a 256 "$@"; fi; }
  release_component() { printf '"%s"' "$1"; }
  release_target() { echo "$PREV_MIST $PREV_MIST_REVISION" >"$work/staged"; }
  }
  rm -f "$work/staged"
  eval "$(sed -n '/^release_stage_previous_mist() {/,/^}$/p' "$here/edge_release.sh")"
  release_stage_previous_mist test-previous >"$work/stage.log" 2>&1
)
stages() { stage "$1" && [ "$(cut -d' ' -f1 "$work/staged" 2>/dev/null)" = "$2" ]; }
stages_revision() { stage "$1" && [ "$(cat "$work/staged" 2>/dev/null)" = "$2 $3" ]; }
refuses() { ! stage "$1" && [ ! -e "$work/staged" ]; }
expect "a build newer than the stable channel's Mist rolls from that Mist" stages v1.2.0 v1.1.0
expect "the staged release carries its source revision" stages_revision v1.2.0 v1.1.0 2222222222222222222222222222222222222222
expect "a build that is the stable channel's Mist rolls from the release before it" stages v1.1.0 v1.0.0
expect "a source build of a released commit never rolls from that same commit" stages 2222222222222222222222222222222222222222 v1.0.0
expect "a source build of another commit rolls from the stable channel's Mist" stages 3333333333333333333333333333333333333333 v1.1.0
expect "a build with no older released Mist stages nothing and fails" refuses v1.0.0
expect "an unknown build version stages nothing and fails" refuses ""
GITOPS_URL="http://127.0.0.1:1" expect "an unreachable release repository stages nothing and fails" refuses v1.2.0
unreachable_is_a_failure() {
  GITOPS_URL="http://127.0.0.1:1" stage v1.2.0
  [ "$?" = 1 ]
}
expect "an unreachable release repository is a failure, not a skip" unreachable_is_a_failure

# ---- shared statistics pages ------------------------------------------------
# pages <previous mist> <shared pages> [reported version]: the scenario's
# previous_mist_serving against an edge whose /dev/shm holds the named pages.
pages() (
  # Used by the function loaded through eval below; $present is a word list.
  # shellcheck disable=SC2034,SC2329,SC2086
  {
  PREV_MIST=$1 P0=1 EDGE_SERVICE=edge STACK_LIB_DIR=$here
  PREV_MIST_REVISION=4c96dd439639035d652ee18b8cecc5d048ed2e1d
  present=$2 reported=${3:-$1}
  mist_pid() { echo 2; }
  stack_exec() {
    local arg
    shift
    case "$1" in
    */s6-setuidgid) echo "Version: $reported, release Generic_x86_64" ;;
    ls) printf '%s\n' $present ;;
    test)
      for arg in $present; do [ "/dev/shm/$arg" = "$3" ] && return 0; done
      return 1
      ;;
    esac
  }
  }
  eval "$(sed -n '/^ *previous_mist_serving() {$/,/^ *}$/p' "$scenario")"
  previous_mist_serving >/dev/null 2>&1
)
rejects_pages() { ! pages "$@"; }
expect "v0.3.40 serves with its single statistics page" pages v0.3.40 "MstStat MstUserlive"
expect "v0.3.44 serves with a statistics index and segment" pages v0.3.44 "MstStatIdx MstStat.2"
expect "v0.3.43 is the first release with a statistics index" pages v0.3.43 "MstStatIdx MstStat.2"
expect "v0.3.44 without its index is not ready" rejects_pages v0.3.44 "MstStat.2"
expect "v0.3.44 without a segment is not ready" rejects_pages v0.3.44 "MstStatIdx"
expect "v0.3.44 on the older page is not ready" rejects_pages v0.3.44 "MstStat"
expect "v0.3.40 with a newer release's pages is not ready" rejects_pages v0.3.40 "MstStat MstStatIdx MstStat.2"

# A build that did not see its own tag names itself after the tag before it and its commit.
expect "a release that names itself by its commit is that release" pages v0.3.72 "MstStatIdx MstStat.2" v0.3.71-7-g4c96dd43
expect "a build of another commit is not the release" rejects_pages v0.3.72 "MstStatIdx MstStat.2" v0.3.71-6-g147a932f
expect "another release is not the release" rejects_pages v0.3.72 "MstStatIdx MstStat.2" v0.3.71

# ---- the edge after a run that stopped halfway ------------------------------
# cleanup_after <installed mist> <running mist> [seed that fails]: the release
# fixtures' release_cleanup against an edge whose image holds the build
# "image"; the edge's programs are stubs under $work/edge.
cleanup_after() (
  # Used by the functions of edge_release.sh.
  # shellcheck disable=SC2034,SC2329
  {
  local root="$work/edge" version
  rm -rf "$root"
  mkdir -p "$root"/{command,bin,proc/7,opt/frameworks/mistserver/bin,etc/frameworks,run/service} "$root/usr/share/frameworks/dist"/{helmsman,mistserver/bin}
  echo image >"$root/usr/share/frameworks/dist/mistserver/bin/MistController"
  echo "$1" >"$root/opt/frameworks/mistserver/bin/MistController"
  : >"$root/opt/frameworks/mistserver/.install.lock"
  echo "$2" >"$root/proc/7/exe"
  version="$root/etc/frameworks/component-versions.env"
  echo MIST_VERSION=staged >"$version"
  echo MIST_VERSION=image >"$version.stack-update"
  # A started Mist runs the installed program.
  cat >"$root/command/s6-svc" <<STUB
#!/bin/sh
echo "\$*" >>"$root/calls"
case "\$*" in
*"-d "*mistserver) rm -f "$root/proc/7/exe" ;;
*"-u "*mistserver | *"-r "*mistserver) cp "$root/opt/frameworks/mistserver/bin/MistController" "$root/proc/7/exe" ;;
esac
STUB
  printf '#!/bin/sh\nshift\nexec "$@"\n' >"$root/command/s6-setuidgid"
  printf '#!/bin/sh\necho 7\n' >"$root/bin/pgrep"
  printf '#!/bin/sh\n:\n' >"$root/bin/chown"
  cat >"$root/usr/share/frameworks/dist/helmsman/helmsman" <<STUB
#!/bin/sh
[ -z "${3:-}" ] || exit 1
[ "\$1" = seed-edge ] && [ ! -e "$root/opt/frameworks/mistserver/bin/MistController" ] || exit 0
cp "$root/usr/share/frameworks/dist/mistserver/bin/MistController" "$root/opt/frameworks/mistserver/bin/"
STUB
  chmod +x "$root"/command/* "$root"/bin/* "$root/usr/share/frameworks/dist/helmsman/helmsman"
  STACK_TARGET=stack STACK_STATE_DIR=$work STACK_SCENARIO=test STACK_LIB_DIR=$here
  stack_exec() {
    local arg args=()
    shift
    for arg in "$@"; do
      args+=("$(sed -E "s#(^|[^[:alnum:]_.])/(usr/share|opt|etc|proc|run|command)/#\\1$root/\\2/#g" <<<"$arg")")
    done
    PATH="$root/bin:$PATH" "${args[@]}"
  }
  pg_fixture() { :; }
  sleep() { :; }
  # The edge's Mist writes a recording the first RECORDING_READS times it is asked.
  mist_api() {
    echo "push_list" >>"$root/calls"
    if [ "$(grep -c push_list "$root/calls")" -le "${RECORDING_READS:-0}" ]; then
      echo '{"push_list":[[7,"live+a","/data/storage/dvr/s/h/segments/x.ts","/data/storage/dvr/s/h/segments/x.ts"]]}'
    else
      echo '{"push_list":[[8,"live+a","rtmp://example.test/a","rtmp://example.test/a"]]}'
    fi
  }
  }
  # shellcheck source=scripts/stack/edge_release.sh
  . "$here/edge_release.sh"
  # shellcheck disable=SC2034 # read by release_cleanup
  RELEASE_EDGES=edge RELEASE_STAGED=staged RELEASE_RESTORE_SECONDS=1
  release_cleanup >"$work/cleanup.log" 2>&1
)
edge_file() { [ "$(cat "$work/edge/$1" 2>/dev/null)" = "$2" ]; }
restores() {
  cleanup_after "$@" && edge_file opt/frameworks/mistserver/bin/MistController image &&
    edge_file proc/7/exe image && edge_file etc/frameworks/component-versions.env MIST_VERSION=image &&
    grep -q helmsman "$work/edge/calls"
}
leaves_mist_running() { restores image image && ! grep -q mistserver "$work/edge/calls"; }
waits_for_recording() {
  RECORDING_READS=2 restores previous previous &&
    [ "$(sed -n '1,4p' "$work/edge/calls" | grep -c push_list)" = 3 ] && [[ "$(sed -n 4p "$work/edge/calls")" == *helmsman* ]]
}
reports_unrestored() { ! cleanup_after previous previous seed-fails; }
expect "a run that stopped on the previous Mist leaves the edge on its own build" restores previous previous
expect "a run that stopped between install and restart leaves the edge on its own build" restores previous image
expect "a run that restored the files but not the process leaves the edge on its own build" restores image previous
expect "a finished run does not restart the edge's Mist" leaves_mist_running
expect "the edge's Mist is replaced only after its recording has ended" waits_for_recording
expect "an edge that cannot be put back fails the cleanup" reports_unrestored

[ "$failures" = 0 ] || { printf '%d failed\n' "$failures"; exit 1; }
