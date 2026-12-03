#!/usr/bin/env bash
# Failure scenario: a slow memory leak in the catalog service, watched until the
# monitoring warns about it, well before the OOMKill.
#
# Usage:
#   ./scenarios/slow-leak.sh                    break it (OOMKill ~6 min after the leak starts)
#   ./scenarios/slow-leak.sh --oom-seconds 120  break it with a faster leak
#   ./scenarios/slow-leak.sh --revert           put everything back
#
# What it does:
#   Sets demo_settings.catalog_leak_enabled (and catalog_leak_oom_seconds) in
#   Postgres. Every catalog pod reads that row at startup and every 30
#   seconds, so it can take up to 30 s to notice the change; while the flag
#   is set the catalog service allocates memory steadily so it reaches its
#   container memory limit (128Mi) about catalog_leak_oom_seconds later, and
#   the kernel OOMKills it. Default 360 s: about 20 MiB/min.
#
#   Until then nothing fails: the catalog keeps serving and every health
#   check is green. The script prints each catalog pod's memory as a share of
#   its limit every 10 seconds, with the app's memory alerts as they fire:
#     SportsStoreMemoryGrowing    the trend reaches the limit within 10 min
#     SportsStoreMemoryNearLimit  over 80% of the limit
#   It stops when SportsStoreMemoryNearLimit fires (or a pod is OOMKilled
#   first) and says how long until the OOMKill. The leak keeps going: the
#   pods are OOMKilled, restart, leak again, and end up in CrashLoopBackOff,
#   so the home page fails (checkout keeps working) until --revert.
#
#   The original settings are saved as annotations on the catalog
#   Deployment, so --revert works from any machine. --revert clears the flag
#   (running pods free their memory within 30 seconds) and restarts the
#   catalog Deployment so pods waiting out the CrashLoopBackOff back-off come
#   back right away.
#
# Reads memory and alerts from Prometheus through the API server's service
# proxy (no port-forward needed).
#
# Env: CLUSTER_NAME, CLUSTER_PROVIDER, NAMESPACE, PF_PORT, BASE_URL (see scenarios/lib.sh)
# shellcheck source=lib.sh disable=SC2034,SC2153
source "$(dirname "$0")/lib.sh"

OOM_SECONDS=360
DEPLOY="$APP_SERVICE-catalog"
CATALOG_PODS="app.kubernetes.io/instance=$APP_SERVICE,app.kubernetes.io/component=catalog"
MON_NAMESPACE=${MON_NAMESPACE:-monitoring}
PROM_SVC=${PROM_SVC:-prometheus-stack-kube-prom-prometheus}
ANN_ENABLED="sports-store.demo/original-catalog-leak-enabled"
ANN_SECONDS="sports-store.demo/original-catalog-leak-oom-seconds"
MODE="break"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --revert) MODE="revert" ;;
    --oom-seconds) OOM_SECONDS=${2:?--oom-seconds needs a value}; shift ;;
    *) die "usage: $0 [--oom-seconds N | --revert]" ;;
  esac
  shift
done
[[ "$OOM_SECONDS" =~ ^[1-9][0-9]*$ ]] || die "--oom-seconds must be a whole number of seconds above 0"
command -v python3 >/dev/null || die "python3 is needed to read Prometheus's answers"

require_app
k get deploy "$DEPLOY" >/dev/null 2>&1 || die "Deployment $DEPLOY not found in $KUBE_CONTEXT/$NAMESPACE"

annotation() { k get deploy "$DEPLOY" -o jsonpath="{.metadata.annotations.${1//./\\.}}"; }
settings()   { psql_on "$(current_primary)" "SELECT catalog_leak_enabled, catalog_leak_oom_seconds FROM demo_settings" | tr '|' ' '; }
set_leak()   { psql_on "$(current_primary)" "UPDATE demo_settings SET catalog_leak_enabled = $1, catalog_leak_oom_seconds = $2" >/dev/null; }

# prom EXPR -> one "LABEL VALUE" line per series (LABEL = pod, else alertname)
prom() {
  local q
  q=$(python3 -I -c 'import sys, urllib.parse; print(urllib.parse.quote(sys.argv[1]))' "$1")
  kubectl --context "$KUBE_CONTEXT" get --raw \
    "/api/v1/namespaces/$MON_NAMESPACE/services/$PROM_SVC:9090/proxy/api/v1/query?query=$q" 2>/dev/null \
  | python3 -I -c '
import json, sys
try:
    res = json.load(sys.stdin)["data"]["result"]
except Exception:
    sys.exit(0)
for r in res:
    m = r["metric"]
    print(m.get("pod") or m.get("alertname") or "-", r["value"][1])'
}

if [[ "$MODE" == revert ]]; then
  enabled=$(annotation "$ANN_ENABLED")
  seconds=$(annotation "$ANN_SECONDS")
  [[ -n "$enabled" ]] || die "no saved state on Deployment $DEPLOY; nothing to revert (or it was reverted already)"
  echo "==> Restoring catalog leak settings (enabled $enabled, OOM in ${seconds} s)"
  set_leak "$enabled" "$seconds"
  k annotate deploy "$DEPLOY" "$ANN_ENABLED-" "$ANN_SECONDS-" >/dev/null
  echo "==> Restarting Deployment $DEPLOY (frees the memory now and skips any CrashLoopBackOff back-off)"
  k rollout restart deploy "$DEPLOY" >/dev/null
  k rollout status deploy "$DEPLOY" --timeout=180s >/dev/null
  k get pods -l "$CATALOG_PODS"
  echo "Reverted."
  exit 0
fi

[[ -z "$(annotation "$ANN_ENABLED")" ]] || die "already broken (Deployment $DEPLOY has saved state); run ${RUN_PREFIX}$0 --revert first"
read -r orig_enabled orig_seconds <<<"$(settings)"
[[ -n "$orig_seconds" ]] || die "couldn't read demo_settings (is the app on a version with the catalog leak scenario?)"
[[ "$orig_enabled" == f ]] || die "demo_settings.catalog_leak_enabled is already set; clear it first"
[[ -n "$(prom 'vector(1)')" ]] || die "can't query Prometheus (svc/$PROM_SVC in $MON_NAMESPACE) through the API server"

restarts() {
  k get pods -l "$CATALOG_PODS" -o jsonpath='{range .items[*]}{.status.containerStatuses[0].restartCount}{"\n"}{end}' \
    | awk '{s += $1} END {print s + 0}'
}
base_restarts=$(restarts)

echo "==> Saving current settings on Deployment $DEPLOY (enabled false, OOM in ${orig_seconds} s)"
k annotate deploy "$DEPLOY" "$ANN_ENABLED=false" "$ANN_SECONDS=$orig_seconds" >/dev/null

echo "==> Turning the catalog memory leak on: OOMKill expected ~${OOM_SECONDS} s after each pod picks it up (within 30 s)"
set_leak true "$OOM_SECONDS"
start=$SECONDS

sel="namespace=\"$NAMESPACE\", container=\"catalog\", pod=~\"$DEPLOY-[a-z0-9]+-[a-z0-9]+\""
q_mem="max by (pod) (container_memory_working_set_bytes{$sel}) / on (pod) max by (pod) (kube_pod_container_resource_limits{$sel, resource=\"memory\"}) * 100"
q_alerts="max by (alertname) (ALERTS{namespace=\"$NAMESPACE\", container=\"catalog\", alertstate=\"firing\", alertname=~\"SportsStoreMemory.*\"})"
q_leaking="max(sports_store_catalog_leak_active{namespace=\"$NAMESPACE\"})"

echo "==> Catalog memory (% of its limit), every 10 s"
picked_up="" growing="" near="" oomed=""
deadline=$(( OOM_SECONDS + 120 ))
while (( SECONDS - start < deadline )); do
  t=$(( SECONDS - start ))
  [[ -z "$picked_up" && "$(prom "$q_leaking" | awk '{print $2}')" == 1 ]] && picked_up=$t
  mem=$(prom "$q_mem" | sort | awk '{sub(/^.*-/, "", $1); printf "  %s %3.0f%%", $1, $2}')
  alerts=$(prom "$q_alerts" | awk '{sub(/^SportsStore/, "", $1); printf " %s", $1}')
  printf '    T+%3ds %s   alerts:%s\n' "$t" "${mem:-  (no data yet)}" "${alerts:- none}"
  [[ -z "$growing" && "$alerts" == *MemoryGrowing* ]] && growing=$t
  [[ -z "$near" && "$alerts" == *MemoryNearLimit* ]] && near=$t
  if (( $(restarts) > base_restarts )); then oomed=$t; break; fi
  [[ -n "$near" ]] && break
  sleep 10
done

at() { if [[ -n "$1" ]]; then echo "T+${1}s"; else echo "$2"; fi; }
echo
echo "Leak picked up by the catalog pods: $(at "$picked_up" "not seen yet")"
echo "SportsStoreMemoryGrowing fired:     $(at "$growing" "not yet")"
echo "SportsStoreMemoryNearLimit fired:   $(at "$near" "not yet")"
if [[ -n "$oomed" ]]; then
  echo "A catalog pod was OOMKilled at about T+${oomed}s, before the near-limit warning."
elif [[ -n "$near" && -n "$picked_up" ]]; then
  eta=$(( picked_up + OOM_SECONDS - near ))
  (( eta < 0 )) && eta=0
  echo "OOMKill expected in about ${eta} s (leak picked up at T+${picked_up}s + ${OOM_SECONDS} s)."
fi

cat <<EOF

Broken. demo_settings.catalog_leak_enabled is set: the catalog pods keep
leaking, are OOMKilled, restart, leak again, and end up in CrashLoopBackOff.
While no catalog pod is up the home page fails; checkout keeps working.
On the dashboard (Pods & memory): the catalog pods' lines climb toward the
100% line, then OOMKills and crash-looping pods count up.
Revert with: ${RUN_PREFIX}$0 --revert
EOF
