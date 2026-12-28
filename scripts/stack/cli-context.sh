#!/usr/bin/env bash
# Configure the mounted CLI binary to talk to the disposable stack services.
# The platform token is resolved through the same manifest path as an operator
# invocation. Compose has already parsed the generated stack env file.
#
# The default manifest carries only the token's env file, which is enough for
# commands that reach the control plane through the context (admin ...). A
# cluster command (cluster edges, cluster nodes, ...) loads a cluster manifest,
# which the CLI accepts only with at least one host: such a scenario calls
# stack_cli_cluster_context first. cli/cmd/stack_cli_manifest_test.go loads
# both manifests with the CLI's loader and checks every stack script's cluster
# command for that call.
set -uo pipefail

: "${STACK_STATE_DIR:?}"
: "${STACK_SLOT:?}"
: "${STACK_REPO:=/repo}"
[ -n "${SERVICE_TOKEN:-}" ] || { echo 'stack CLI context: missing SERVICE_TOKEN' >&2; exit 2; }
[ -x "$STACK_REPO/bin/cli" ] || { echo 'stack CLI context: build with make build-bin-cli' >&2; exit 2; }
umask 077
printf 'SERVICE_TOKEN=%s\n' "$SERVICE_TOKEN" >"$STACK_STATE_DIR/cli-auth.env"

export XDG_CONFIG_HOME="$STACK_STATE_DIR/cli-xdg"
export XDG_DATA_HOME="$STACK_STATE_DIR/cli-xdg-data"
mkdir -p "$XDG_CONFIG_HOME/frameworks" "$XDG_DATA_HOME"

# stack_cli_write_config <manifest path> [cluster id] [foghorn host]: points the
# stack context at the manifest. With a cluster id, the context names that
# cluster and reaches one Foghorn replica directly, cell A's first unless a host
# is named, on its internal gRPC port. Every gRPC endpoint serves an
# internal-pki leaf, which the CLI verifies with the internal CA, as an
# operator's context does.
stack_cli_write_config() {
  local manifest=$1 cluster=${2:-} foghorn=${3:-foghorn} cluster_line='' foghorn_line=''
  if [ -n "$cluster" ]; then
    cluster_line="
    cluster_id: $cluster"
    foghorn_line="
      foghorn_grpc_addr: $foghorn:${FOGHORN_INTERNAL_GRPC_PORT:-18019}"
  fi
  cat >"$XDG_CONFIG_HOME/frameworks/config.yaml" <<EOF
current: stack
contexts:
  stack:
    name: stack
    persona: platform
    access_mode: local$cluster_line
    endpoints:
      bridge_url: http://bridge:18000
      quartermaster_grpc_addr: quartermaster:19002
      purser_grpc_addr: purser:19003
      bosun_grpc_addr: ${STACK_BOSUN_GRPC_ADDR:-bosun:19009}
      commodore_grpc_addr: commodore:19001$foghorn_line
      use_tls: true
      tls_ca_cert: ${GRPC_TLS_CA_PATH:?stack CLI context: missing GRPC_TLS_CA_PATH}
    gitops:
      source: manifest
      manifest_path: "$manifest"
EOF
}

# stack_cli_cluster_context <work dir> <cluster id> [a|b]: writes a cluster
# manifest for that cell (A by default) into the work dir, as an operator's is:
# one host, the cluster, its Foghorn, and the service token in its env files. The
# stack context then names that cluster and manifest and reaches that cell.
stack_cli_cluster_context() {
  local work=$1 cluster=$2 cell=${3:-a} foghorn=foghorn
  [ -n "$work" ] && [ -n "$cluster" ] || { echo 'stack_cli_cluster_context: need a work dir and a cluster id' >&2; return 2; }
  [ "$cell" = a ] || foghorn=foghorn-$cell
  mkdir -p "$work" && cp "$STACK_STATE_DIR/cli-auth.env" "$work/cli-auth.env" || return 1
  cat >"$work/cli-manifest.yaml" <<YAML
version: v1
type: cluster
profile: dev
root_domain: frameworks.test
env_files:
  - cli-auth.env
hosts:
  stack-$cell:
    external_ip: 127.0.0.1
    cluster: $cluster
clusters:
  $cluster:
    name: Stack Media $(tr a-z A-Z <<<"$cell")
    type: edge
    cell: cell-$cell
    control_cell: cell-$cell
services:
  foghorn-$cell:
    enabled: true
    mode: native
    deploy: foghorn
    host: stack-$cell
    cluster: $cluster
YAML
  stack_cli_write_config "$work/cli-manifest.yaml" "$cluster" "$foghorn"
}

manifest_path=${STACK_CLI_MANIFEST:-$STACK_STATE_DIR/cli-manifest.yaml}
if [ -z "${STACK_CLI_MANIFEST:-}" ]; then
  cat >"$manifest_path" <<EOF
version: v1
type: cluster
env_files:
  - cli-auth.env
EOF
fi
stack_cli_write_config "$manifest_path"
