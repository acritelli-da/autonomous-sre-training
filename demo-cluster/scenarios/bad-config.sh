#!/usr/bin/env bash
# Failure scenario: a bad config push. One value in the app's ConfigMap changes,
# with no deploy and no restart, and part of the home page traffic starts
# failing about a minute later.
#
# Usage:
#   ./scenarios/bad-config.sh                   break it (CATALOG_TIMEOUT -> 500us)
#   ./scenarios/bad-config.sh --timeout 1ms     break it with a different value
#   ./scenarios/bad-config.sh --revert          put the original value back
#
# What it does:
#   Edits CATALOG_TIMEOUT in the sports-store-config ConfigMap from "10s" to
#   "500us": someone tightening it to 500ms types the wrong unit. The catalog
#   answers in about 0.5 ms at the median (2.5 ms at p99), so on kind about
#   one home page in six fails under the load generator's traffic; "1ms"
#   fails only ~3%, "10ms" almost none.
#   The app mounts that ConfigMap and re-reads it
#   every 10 seconds; the kubelet refreshes the mounted files within about a
#   minute, so the change reaches the running pods with no rollout. From then
#   on, any home page whose catalog call takes longer than the new timeout
#   fails with a 500: cache misses, Postgres reads, busy moments. Checkout
#   doesn't use the catalog and keeps working, and every pod stays Ready (the
#   readiness check only looks at Postgres).
#
#   The script samples the home page before and after, and waits until every
#   app pod has logged "config reloaded" with the new value.
#
#   The ConfigMap is labelled k8sgpt-detection-pack.io/critical=true, so the
#   autonomous-sre-training k8s-watcher reports the change if it's installed.
#
#   The original value is saved as an annotation on the app Deployment (not
#   on the ConfigMap, so the ConfigMap only changes once). --revert puts it
#   back, the same way. A `helm upgrade` also restores the chart's value.
#
# Env: CLUSTER_NAME, CLUSTER_PROVIDER, NAMESPACE, PF_PORT, BASE_URL (see scenarios/lib.sh)
#      SAMPLES  home page requests per sample (default 60)
# shellcheck source=lib.sh disable=SC2034,SC2153
source "$(dirname "$0")/lib.sh"

BAD_TIMEOUT=500us
SAMPLES=${SAMPLES:-60}
CONFIGMAP="$APP_SERVICE-config"
KEY=CATALOG_TIMEOUT
ANN="sports-store.demo/original-catalog-timeout"
APP_PODS="app.kubernetes.io/name=$APP_SERVICE,app.kubernetes.io/component=web"
MODE="break"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --revert) MODE="revert" ;;
    --timeout) BAD_TIMEOUT=${2:?--timeout needs a value, e.g. 500us}; shift ;;
    *) die "usage: $0 [--timeout DURATION | --revert]" ;;
  esac
  shift
done
[[ "$BAD_TIMEOUT" =~ ^[0-9]+(ns|us|ms|s|m)$ ]] || die "--timeout must be a duration like 500us or 2ms"

require_app
k get configmap "$CONFIGMAP" >/dev/null 2>&1 || die "ConfigMap $CONFIGMAP not found in $KUBE_CONTEXT/$NAMESPACE (is the chart at 0.5.0 or later?)"

annotation()  { k get deploy "$APP_SERVICE" -o jsonpath="{.metadata.annotations.${1//./\\.}}"; }
current()     { k get configmap "$CONFIGMAP" -o jsonpath="{.data.$KEY}"; }
set_timeout() { k patch configmap "$CONFIGMAP" --type merge -p "{\"data\":{\"$KEY\":\"$1\"}}" >/dev/null; }
app_pods()    { k get pods -l "$APP_PODS" -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"|"}{.metadata.name}{"\n"}{end}' | sed -n 's/^|//p'; }

# sample LABEL -> home page results over $SAMPLES requests
sample() {
  local i out ok=0 err=0 other=0
  : >"$SCENARIO_TMP/times"
  for i in $(seq 1 "$SAMPLES"); do
    out=$(curl -s -o /dev/null -m 15 -w '%{http_code} %{time_total}' "$BASE_URL/" || echo "000 0")
    case "${out%% *}" in
      200) ok=$((ok + 1)) ;;
      5??) err=$((err + 1)) ;;
      *)   other=$((other + 1)) ;;
    esac
    echo "${out#* }" >>"$SCENARIO_TMP/times"
    sleep 0.1
  done
  printf '    %-24s %3d ok   %3d 5xx (%3d%%)%s   avg %4.0f ms\n' "$1" "$ok" "$err" $((err * 100 / SAMPLES)) \
    "$( ((other)) && echo "   $other other" )" "$(awk '{s += $1} END {print s / NR * 1000}' "$SCENARIO_TMP/times")"
}

# wait_reload VALUE SINCE_SECONDS -> waits until every app pod logged the change
wait_reload() {
  local value=$1 since=$2 start=$SECONDS pods done_count total pod
  local needle="-> \\\"$value\\\""
  while (( SECONDS - start < 150 )); do
    pods=$(app_pods)
    total=$(wc -w <<<"$pods" | tr -d ' ')
    done_count=0
    for pod in $pods; do
      k logs "$pod" --since="$(( SECONDS - since + 5 ))s" 2>/dev/null | grep 'config reloaded' | grep -qF -- "$needle" \
        && done_count=$((done_count + 1))
    done
    if (( total > 0 && done_count == total )); then
      info "all $total app pods applied $KEY=$value after $(( SECONDS - since ))s"
      return 0
    fi
    sleep 5
  done
  echo "${C_BAD}Only $done_count of $total app pods logged the change within 150 s.${C_0} Check: kubectl --context $KUBE_CONTEXT -n $NAMESPACE logs -l $APP_PODS | grep config"
  return 1
}

ensure_base_url

if [[ "$MODE" == revert ]]; then
  orig=$(annotation "$ANN")
  [[ -n "$orig" ]] || die "no saved state on Deployment $APP_SERVICE; nothing to revert (or it was reverted already)"
  echo "==> Restoring $KEY in ConfigMap $CONFIGMAP: $(current) -> $orig"
  set_timeout "$orig"
  changed=$SECONDS
  k annotate deploy "$APP_SERVICE" "$ANN-" >/dev/null
  echo "==> Waiting for the app pods to pick it up (usually within about a minute)"
  wait_reload "$orig" "$changed" || true
  echo "==> Home page, $SAMPLES requests"
  sample "after revert"
  echo "Reverted."
  exit 0
fi

[[ -z "$(annotation "$ANN")" ]] || die "already broken (Deployment $APP_SERVICE has saved state); run ${RUN_PREFIX}$0 --revert first"
orig=$(current)
[[ -n "$orig" ]] || die "ConfigMap $CONFIGMAP has no $KEY (is the catalog service enabled?)"
[[ "$orig" != "$BAD_TIMEOUT" ]] || die "$KEY is already $BAD_TIMEOUT"

echo "==> Home page, $SAMPLES requests"
sample "baseline ($KEY=$orig)"

echo "==> Saving the current value on Deployment $APP_SERVICE ($KEY=$orig)"
k annotate deploy "$APP_SERVICE" "$ANN=$orig" >/dev/null
echo "==> Changing $KEY in ConfigMap $CONFIGMAP: $orig -> $BAD_TIMEOUT (no restart)"
set_timeout "$BAD_TIMEOUT"
changed=$SECONDS
echo "==> Waiting for the app pods to pick it up (usually within about a minute)"
wait_reload "$BAD_TIMEOUT" "$changed" || true
sample "with $KEY=$BAD_TIMEOUT"
k get pods -l "$APP_PODS"

cat <<EOF

Broken. The app's catalog client now gives up after $BAD_TIMEOUT, so home pages
whose catalog call is slower than that fail with a 500. No pod restarted and
every pod is Ready; the only change is one key in ConfigMap $CONFIGMAP.
On the dashboard: App errors (5xx) and the Health Score move; Catalog
latency doesn't (the catalog service answers, the app just stops waiting).
The app logs say why: kubectl --context $KUBE_CONTEXT -n $NAMESPACE logs -l $APP_PODS | grep -E 'config reloaded|catalog service'
Revert with: ${RUN_PREFIX}$0 --revert
EOF
