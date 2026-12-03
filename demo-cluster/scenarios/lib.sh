#!/usr/bin/env bash
# Shared helpers for the failure scenarios. Source it, don't run it.
#
# Builds on scripts/lib.sh: every scenario acts only on the demo cluster
# ($CLUSTER_PROVIDER-$CLUSTER_NAME, default kind-demo-cluster) and checks that
# its context points at that cluster before it changes anything.
#
#   NAMESPACE=demo-apps    where up.sh installs the sports-store app
#   PF_PORT=18080          local port for the scenarios' own port-forward to
#                          the store (bad-config.sh, cache-outage.sh)
#   BASE_URL               the store's URL, if you already have one (then no
#                          port-forward is started)

# The scenarios read the variables set here.
# shellcheck disable=SC2034
SCENARIOS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../scripts/lib.sh
source "$SCENARIOS_DIR/../scripts/lib.sh"
load_env

set -euo pipefail

NAMESPACE="${NAMESPACE:-demo-apps}"
APP_SERVICE="sports-store"              # web app Deployment and Service
DB_CLUSTER="sports-store-db"            # CloudNativePG cluster
CACHE_DEPLOY="sports-store-valkey"      # Valkey Deployment (catalog cache)
MON_NAMESPACE="monitoring"
PROM_SVC="prometheus-stack-kube-prom-prometheus"
PF_PORT="${PF_PORT:-18080}"

if [[ -t 1 ]]; then C_BAD=$'\e[31m'; C_DIM=$'\e[2m'; C_0=$'\e[0m'; else C_BAD=; C_DIM=; C_0=; fi

info() { echo "  ${C_DIM}$*${C_0}"; }

# A scratch directory and the port-forward (if one was started) are cleaned
# up on exit.
SCENARIO_TMP="$(mktemp -d "${TMPDIR:-/tmp}/demo-scenario.XXXXXX")"
_PF_PID=""
_scenario_cleanup() {
  if [[ -n "$_PF_PID" ]]; then
    { kill "$_PF_PID" && wait "$_PF_PID"; } 2>/dev/null || true
  fi
  rm -rf "$SCENARIO_TMP"
}
trap _scenario_cleanup EXIT

# k ARGS...: kubectl on the demo cluster, in $NAMESPACE.
k() { demo_kubectl -n "$NAMESPACE" "$@"; }

# require_app: exit unless the demo cluster is reachable and the app's
# Postgres cluster is installed.
require_app() {
  require_demo_cluster
  k get cluster "$DB_CLUSTER" >/dev/null 2>&1 \
    || die "CloudNativePG cluster '$DB_CLUSTER' not found in $NAMESPACE. Run ${RUN_PREFIX}./scripts/up.sh first."
}

current_primary() { k get cluster "$DB_CLUSTER" -o jsonpath='{.status.currentPrimary}' 2>/dev/null || true; }

# psql_on POD SQL: run SQL in the app database as the postgres superuser.
psql_on() { k exec "$1" -c postgres -- psql -U postgres -d app -tAX -c "$2"; }

http_status() { curl -s -o /dev/null -m "${HTTP_TIMEOUT:-5}" -w '%{http_code}' "$1" || true; }

# ensure_base_url: set BASE_URL, port-forwarding the store's Service to
# localhost:$PF_PORT unless BASE_URL is already set.
ensure_base_url() {
  [[ -n "${BASE_URL:-}" ]] && return
  BASE_URL="http://localhost:$PF_PORT"
  if curl -s -o /dev/null -m 2 "$BASE_URL/livez"; then
    die "port $PF_PORT is already in use; stop whatever is listening there or set PF_PORT"
  fi
  # kubectl directly, not k(): backgrounding a function makes $! a subshell.
  kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" port-forward "svc/$APP_SERVICE" "$PF_PORT:80" \
    >"$SCENARIO_TMP/port-forward.log" 2>&1 &
  _PF_PID=$!
  local i
  for i in $(seq 1 30); do
    [[ "$(http_status "$BASE_URL/livez")" == 200 ]] && { info "port-forwarding svc/$APP_SERVICE -> $BASE_URL"; return; }
    sleep 1
  done
  die "port-forward to svc/$APP_SERVICE failed: $(cat "$SCENARIO_TMP/port-forward.log")"
}
