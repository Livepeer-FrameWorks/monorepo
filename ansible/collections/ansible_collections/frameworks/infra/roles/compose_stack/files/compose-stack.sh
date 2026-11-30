#!/bin/sh
# compose-stack.sh <action> <project-dir> [arguments]
#
#   pull <attempts> <policy: policy|missing|always>   pull images, with retries
#   up <recreate: auto|always|never> <wait: true|false> <wait-timeout>
#                                                     apply, images already pulled
#   restart                                           restart the containers
#   stop                                              create missing containers, stop all
#   running                                           print "running=<count>"
#   status                                            print each container's status
#
# Everything this script prints goes into Ansible output, and Ansible prints a
# failed module's message and every module warning even under no_log. Docker
# and Compose output, container logs, commands and labels can hold private
# settings, so none of it leaves this script: output is kept in a shell
# variable only to choose a fixed text. up, restart and stop print "changed"
# when they changed a container. A failed action prints
# "docker compose <action> failed with exit status <n>: <cause>" (pull prints
# "pull failed: <cause>") and exits with a non-zero status. When Compose
# succeeds with waiting on but a container is not ready, up exits with 1 and
# prints "docker compose up reported success, but <problem>".
set -u

action=$1
project_dir=$2
shift 2

# The server community.docker's modules use: DOCKER_HOST or the local socket,
# never the current Docker context, which can name another server.
docker_host=${DOCKER_HOST:-}
if [ -z "$docker_host" ]; then
  docker_host=unix:///var/run/docker.sock
fi
enabled() {
  case $1 in
    1 | [Yy] | [Yy][Ee][Ss] | [Oo][Nn] | [Tt] | [Tt][Rr][Uu][Ee]) return 0 ;;
    *) return 1 ;;
  esac
}
tls_flag=
if enabled "${DOCKER_TLS_VERIFY:-}"; then
  tls_flag=--tlsverify
elif enabled "${DOCKER_TLS:-}"; then
  tls_flag=--tls
fi

docker_cli() {
  # No stdin: Docker and Compose must not wait for an answer to a prompt.
  if [ -n "$tls_flag" ]; then
    docker --host "$docker_host" "$tls_flag" "$@" </dev/null
  else
    docker --host "$docker_host" "$@" </dev/null
  fi
}

compose() {
  docker_cli compose --ansi never --project-directory "$project_dir" "$@"
}

shell_quote() {
  case $1 in
    '' | *[!A-Za-z0-9_./:=@%+,-]*) printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")" ;;
    *) printf '%s' "$1" ;;
  esac
}

# Each pattern is checked on its own, so a line that fits two causes reports
# both. Messages must start as Docker and Compose print them; only their
# variable parts match anything.
apply_causes() {
  while IFS= read -r line; do
    docker_causes "$line"
    case $line in
      'Error response from daemon: '*': Bind for '*' failed: port is already allocated'* | \
        'Error response from daemon: '*'failed to bind host port '*': address already in use'* | \
        'Error response from daemon: '*': listen '*': bind: address already in use'*) echo port ;;
    esac
    case $line in
      'Error response from daemon: No such image: '*) echo image ;;
    esac
    case $line in
      'Error response from daemon: invalid mount config for type '* | \
        'Error response from daemon: '*'error mounting "'*'" to rootfs at "'*) echo mount ;;
    esac
    case $line in
      'network '*' declared as external, but could not be found' | \
        'Error response from daemon: network '*' not found'* | \
        'Error response from daemon: failed to set up container networking: network '*' not found'*) echo network ;;
    esac
    case $line in
      'Error response from daemon: Conflict. The container name "'*'" is already in use by container "'*) echo conflict ;;
    esac
    case $line in
      'container '*' is unhealthy' | 'container '*' exited ('*')' | 'dependency failed to start: container '* | \
        'service "'*"\" didn't complete successfully: exit "*) echo health ;;
    esac
    case $line in
      'application not healthy after '*) echo timeout ;;
    esac
  done
}

# Registry errors reach Compose with different prefixes, so these patterns
# match inside a line.
pull_causes() {
  while IFS= read -r line; do
    docker_causes "$line"
    case $line in
      *'dial tcp: lookup '*': no such host'* | *'dial tcp: lookup '*': i/o timeout'* | \
        *'dial tcp: lookup '*': server misbehaving'* | \
        *'dial tcp: lookup '*': Temporary failure in name resolution'*) echo dns ;;
    esac
    case $line in
      *'dial tcp '[0-9[]*': connect: connection refused'* | *'dial tcp '[0-9[]*': i/o timeout'* | \
        *'dial tcp '[0-9[]*': connect: network is unreachable'* | *'dial tcp '[0-9[]*': connect: no route to host'* | \
        *': net/http: TLS handshake timeout'* | \
        *'(Client.Timeout exceeded while awaiting headers)'*) echo connection ;;
    esac
    case $line in
      *': tls: failed to verify certificate: '*) echo certificate ;;
    esac
    case $line in
      *': unauthorized: authentication required'* | *': no basic auth credentials'* | \
        *': error from registry: denied'*) echo access ;;
    esac
    case $line in
      *'pull access denied for '*', repository does not exist or may require '*) echo access_or_missing ;;
    esac
    case $line in
      *'manifest for '*' not found: manifest unknown'* | \
        *'failed to resolve reference "'*'": '*': not found'*) echo missing ;;
    esac
    case $line in
      *'no matching manifest for '*' in the manifest list entries'*) echo platform ;;
    esac
    case $line in
      *'toomanyrequests: '*) echo rate ;;
    esac
    case $line in
      *'failed to register layer: '*': no space left on device'*) echo disk ;;
    esac
  done
}

docker_causes() {
  case $1 in
    'Cannot connect to the Docker daemon at '*'. Is the docker daemon running?'* | \
      'failed to connect to the docker API at '* | \
      "unable to get image '"*"': Cannot connect to the Docker daemon at "*'. Is the docker daemon running?'*) echo docker ;;
  esac
  case $1 in
    'permission denied while trying to connect to the Docker daemon socket at '* | \
      'permission denied while trying to connect to the docker API at '*) echo permission ;;
  esac
}

cause_text() {
  case $1 in
    '') echo 'unknown cause' ;;
    port) echo 'a published port is already in use on the host' ;;
    image) echo 'a required image is missing on the host' ;;
    docker) echo 'Docker is not running or cannot be reached' ;;
    permission) echo 'no permission to use Docker' ;;
    mount) echo 'a volume or bind mount failed' ;;
    network) echo 'a required Docker network does not exist' ;;
    conflict) echo 'another container already uses a container name' ;;
    health) echo 'a container or a dependency is unhealthy or failed' ;;
    timeout) echo 'the containers were not ready within the wait timeout' ;;
    dns) echo "the registry's name could not be resolved (DNS)" ;;
    connection) echo 'the registry could not be reached' ;;
    certificate) echo "the registry's TLS certificate is not trusted" ;;
    access) echo 'the registry refused access' ;;
    access_or_missing) echo 'the image does not exist or the registry refused access' ;;
    missing) echo 'the image or tag does not exist' ;;
    platform) echo "the image has no version for this host's CPU" ;;
    rate) echo "the registry's rate limit was reached" ;;
    disk) echo "the host's disk is full" ;;
    *) echo 'more than one known cause was reported' ;;
  esac
}

# failure_cause <apply_causes|pull_causes> reads $output. A project Compose
# cannot read is recognized by asking Compose, not by its message. printf is a
# shell builtin, so the output never becomes a process argument.
failure_cause() {
  if ! compose config --quiet >/dev/null 2>&1; then
    printf 'Docker Compose cannot read its configuration. To see why, run this on the host; its output can show private settings: docker compose --project-directory %s config --quiet\n' \
      "$(shell_quote "$project_dir")"
    return
  fi
  cause_text "$(printf '%s\n' "$output" | "$1" | sort -u)"
}

# fail <action> <exit status>
fail() {
  printf 'docker compose %s failed with exit status %s: %s\n' "$1" "$2" "$(failure_cause apply_causes)"
  exit "$2"
}

# The IDs of the project's containers, stopped ones included. Compose knows its
# project by name, so its answer holds for any path to the directory. When it
# cannot read the project, containers are found by the directory they were
# created from.
container_ids() {
  if found=$(compose ps --all --quiet 2>/dev/null); then
    printf '%s\n' "$found"
    return 0
  fi
  found=$(docker_cli ps --all --quiet --no-trunc \
    --filter "label=com.docker.compose.project.working_dir=$project_dir" 2>/dev/null) || return 1
  physical_dir=$(pwd -P)
  if [ "$physical_dir" != "$project_dir" ]; then
    also=$(docker_cli ps --all --quiet --no-trunc \
      --filter "label=com.docker.compose.project.working_dir=$physical_dir" 2>/dev/null) || return 1
    found="$found
$also"
  fi
  printf '%s\n' "$found"
}

# One line per container: its ID, when it last started and its state.
containers() {
  ids=$(container_ids) || return 1
  ids=$(printf '%s\n' "$ids" | sed '/^$/d')
  [ -n "$ids" ] || return 0
  # shellcheck disable=SC2086 # one word per container ID
  states=$(docker_cli container inspect --format '{{.Id}} {{.State.StartedAt}} {{.State.Status}}' $ids 2>/dev/null) || return 1
  printf '%s\n' "$states" | sort
}

# Whether Compose's progress output names a resource it worked on.
reported_change() {
  printf '%s\n' "$output" | grep -Eq \
    '^ (Container|Network|Volume) .* (Creating|Created|Recreate|Recreated|Starting|Started|Restarting|Restarted|Removing|Removed)$'
}

# compare_with_before prints "changed" unless the containers are known to be
# the same as in $before. A comparison that failed reports a change rather than
# hide one.
compare_with_before() {
  after=$(containers)
  after_status=$?
  if [ "$before_status" -ne 0 ] || [ "$after_status" -ne 0 ] || [ "$before" != "$after" ] || [ "$worked" = yes ]; then
    printf 'changed\n'
  fi
}

logs_command() {
  printf 'docker compose --project-directory %s logs --no-color --tail 200' "$(shell_quote "$project_dir")"
  if [ $# -gt 0 ]; then
    printf ' %s' "$(shell_quote "$1")"
  fi
  printf '\n'
}

print_status() {
  if ! ids=$(container_ids); then
    printf 'Container status could not be read. To view the project logs on the host:\n'
    logs_command
    return
  fi
  ids=$(printf '%s\n' "$ids" | sed '/^$/d')
  if [ -z "$ids" ]; then
    printf 'No containers found for this project. To view the project logs on the host:\n'
    logs_command
    return
  fi
  # The service name comes last because it is the one field that could contain
  # the separator.
  # shellcheck disable=SC2086 # one word per container ID
  rows=$(docker_cli container inspect --format '{{.Name}}|{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}|{{.State.ExitCode}}|{{.State.OOMKilled}}|{{.RestartCount}}|{{index .Config.Labels "com.docker.compose.service"}}' $ids 2>/dev/null)
  inspect_status=$?
  if [ -n "$rows" ]; then
    printf '%s\n' "$rows" | while IFS='|' read -r name state health exit_code oom_killed restarts service; do
      printf 'service=%s container=%s state=%s health=%s exit_code=%s oom_killed=%s restarts=%s\n' \
        "$(shell_quote "$service")" "${name#/}" "$state" "$health" "$exit_code" "$oom_killed" "$restarts"
      printf 'Logs, on the host:\n'
      logs_command "$service"
    done
  fi
  if [ "$inspect_status" -ne 0 ]; then
    printf 'Container status could not be read. To view the project logs on the host:\n'
    logs_command
  fi
}

pull_images() {
  attempts=$1
  delay=${COMPOSE_PULL_BACKOFF_SECONDS:-5}
  attempt=1
  case $2 in
    policy) set -- ;;
    missing | always) set -- --policy "$2" ;;
    *)
      printf 'pull failed: invalid compose pull policy\n'
      exit 2
      ;;
  esac
  while :; do
    if output=$(compose pull --quiet "$@" 2>&1); then
      exit 0
    fi
    cause=$(failure_cause pull_causes)
    if [ "$attempt" -ge "$attempts" ]; then
      printf 'pull failed: %s\n' "$cause"
      exit 1
    fi
    # The verdict is the only stdout line.
    printf 'pull attempt %s/%s failed; retrying in %ss: %s\n' "$attempt" "$attempts" "$delay" "$cause" >&2
    sleep "$delay"
    delay=$((delay * 2))
    attempt=$((attempt + 1))
  done
}

# problems_in_rows prints one word per container of $services that is not
# ready. It ignores `compose run` containers and services that are no longer
# in the project. A container that exited with 0 is accepted whatever its
# health check last said: only Compose knows whether the service was meant to
# finish, so one that stopped by mistake with 0 is not found here.
problems_in_rows() {
  newline='
'
  while IFS='|' read -r one_off state health exit_code service; do
    case $one_off in
      True) continue ;;
      False) ;;
      *)
        echo unread
        continue
        ;;
    esac
    case $service in
      '' | '<no value>')
        echo unread
        continue
        ;;
    esac
    case "$newline$services$newline" in
      *"$newline$service$newline"*) ;;
      *) continue ;;
    esac
    case $state in
      running)
        case $health in
          healthy | none) ;;
          starting) echo starting ;;
          unhealthy) echo unhealthy ;;
          *) echo failed ;;
        esac
        ;;
      created | restarting | paused | removing) echo not_running ;;
      exited)
        if [ "$exit_code" != 0 ]; then
          echo failed
        fi
        ;;
      *) echo failed ;;
    esac
  done
}

# read_problems reads the list and the states of the project's containers and
# prints each kind of problem once. Only "unread" means the states could not be
# read, for example because a container disappeared after it was listed.
read_problems() {
  if ! ids=$(compose ps --all --quiet 2>/dev/null); then
    echo unlisted
    return
  fi
  ids=$(printf '%s\n' "$ids" | sed '/^$/d')
  if [ -z "$ids" ]; then
    return
  fi
  # The service name comes last because it is the one field that could contain
  # the separator.
  # shellcheck disable=SC2086 # one word per container ID
  if ! rows=$(docker_cli container inspect --format '{{index .Config.Labels "com.docker.compose.oneoff"}}|{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}|{{.State.ExitCode}}|{{index .Config.Labels "com.docker.compose.service"}}' $ids 2>/dev/null) ||
    [ "$(printf '%s\n' "$rows" | wc -l)" -ne "$(printf '%s\n' "$ids" | wc -l)" ]; then
    echo unread
    return
  fi
  found_problems=$(printf '%s\n' "$rows" | problems_in_rows | sort -u)
  case $found_problems in
    *unread*) echo unread ;;
    *) printf '%s\n' "$found_problems" ;;
  esac
}

# time_left_in <seconds> reports whether a check that starts in that many
# seconds starts within the wait limit, which counts from $started. The clock
# gives whole seconds, so the time used is rounded up by one: the last check
# can come up to two seconds early but never late. A clock that cannot be read
# or went back leaves no time.
time_left_in() {
  if [ -z "$started" ]; then
    return 1
  fi
  now=$(date +%s 2>/dev/null)
  case $now in
    '' | *[!0-9]*) return 1 ;;
  esac
  if [ "$now" -lt "$last_time" ]; then
    return 1
  fi
  last_time=$now
  [ $((now - started + 1 + $1)) -le "$wait_timeout" ]
}

# wait_until_ready checks the containers after a successful `up --wait`, which
# can exit 0 when its wait limit passes before a container is healthy. It sets
# $problems and fails unless they are ready. The first check always runs; later
# ones, a second apart, only within the limit, and never more than the limit
# has seconds, so a clock that stands still or is set back cannot keep it
# waiting. A Docker command takes its own time.
wait_until_ready() {
  if ! services=$(compose config --services 2>/dev/null); then
    problems=unlisted
    return 1
  fi
  checks=0
  unread=0
  while :; do
    problems=$(read_problems)
    checks=$((checks + 1))
    case $problems in
      '') return 0 ;;
      unread) unread=$((unread + 1)) ;;
      *unlisted* | *unhealthy* | *failed*) return 1 ;;
      *) unread=0 ;;
    esac
    if [ "$unread" -ge 2 ] || [ "$checks" -ge "$wait_timeout" ] || ! time_left_in 1; then
      return 1
    fi
    sleep 1
    if ! time_left_in 0; then
      return 1
    fi
  done
}

problem_text() {
  case $1 in
    starting) echo 'a container was still starting at the wait limit' ;;
    not_running) echo 'a container was not running at the wait limit' ;;
    unhealthy) echo 'a container is unhealthy' ;;
    failed) echo 'a container stopped with an error or is in an unknown state' ;;
    unread | unlisted) echo 'the state of its containers could not be read' ;;
    *) echo 'more than one readiness problem was found' ;;
  esac
}

apply() {
  wait=$2
  wait_timeout=$3
  case $1 in
    auto) set -- ;;
    always) set -- --force-recreate ;;
    never) set -- --no-recreate ;;
    *)
      printf 'docker compose up did not run: invalid recreate mode\n'
      exit 2
      ;;
  esac
  if [ "$wait" = true ]; then
    set -- "$@" --wait --wait-timeout "$wait_timeout"
  fi
  before=$(containers)
  before_status=$?
  started=$(date +%s 2>/dev/null)
  case $started in
    *[!0-9]*) started= ;;
  esac
  last_time=$started
  output=$(compose up --detach --no-color --quiet-pull --pull never "$@" -- 2>&1)
  up_status=$?
  problems=
  if [ "$up_status" -eq 0 ] && [ "$wait" = true ]; then
    wait_until_ready
  fi
  # The comparison comes last, so it covers what happened during the checks.
  worked=no
  # A successful apply leaves containers; finding none means they could not be
  # compared, not that nothing changed.
  if reported_change || { [ "$up_status" -eq 0 ] && [ -z "$(container_ids)" ]; }; then
    worked=yes
  fi
  compare_with_before
  if [ "$up_status" -ne 0 ]; then
    fail up "$up_status"
  fi
  if [ -n "$problems" ]; then
    printf 'docker compose up reported success, but %s\n' "$(problem_text "$problems")"
    exit 1
  fi
}

restart() {
  before=$(containers)
  before_status=$?
  output=$(compose restart -- 2>&1)
  restart_status=$?
  worked=no
  if reported_change; then
    worked=yes
  fi
  compare_with_before
  if [ "$restart_status" -ne 0 ]; then
    fail restart "$restart_status"
  fi
}

# Compose always claims to stop containers, stopped ones included, so only the
# comparison tells whether stopping changed anything.
stop() {
  before=$(containers)
  before_status=$?
  output=$(compose up --detach --no-color --quiet-pull --no-start -- 2>&1)
  stop_status=$?
  worked=no
  if reported_change; then
    worked=yes
  fi
  if [ "$stop_status" -eq 0 ]; then
    if ! created=$(containers) || printf '%s\n' "$created" | grep -Eqv '(^| (created|exited|stopped|killed))$'; then
      output=$(compose stop -- 2>&1)
      stop_status=$?
    fi
  fi
  compare_with_before
  if [ "$stop_status" -ne 0 ]; then
    fail stop "$stop_status"
  fi
}

running() {
  output=$(compose ps --all --quiet 2>&1 >/dev/null)
  ps_status=$?
  if [ "$ps_status" -ne 0 ]; then
    fail ps "$ps_status"
  fi
  if ! current=$(containers); then
    printf 'docker compose ps succeeded but the container states could not be read\n'
    exit 1
  fi
  printf 'running=%s\n' "$(printf '%s\n' "$current" | grep -c ' running$')"
}

# Compose labels containers with the absolute directory it was given.
if ! project_dir=$(CDPATH='' cd -- "$project_dir" 2>/dev/null && pwd) || ! cd -- "$project_dir" 2>/dev/null; then
  printf 'docker compose %s did not run: the project directory does not exist or cannot be entered\n' "$action"
  exit 1
fi

case $action in
  pull) pull_images "$@" ;;
  up) apply "$@" ;;
  restart) restart ;;
  stop) stop ;;
  running) running ;;
  status) print_status ;;
  *)
    printf 'unknown action\n'
    exit 2
    ;;
esac
