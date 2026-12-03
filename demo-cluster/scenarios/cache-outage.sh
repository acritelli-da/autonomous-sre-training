#!/usr/bin/env bash
# Failure scenario: take the catalog cache away while Postgres catalog reads are
# slow, so every home page view pays the full database cost.
#
# Usage:
#   ./scenarios/cache-outage.sh                  break it (300 ms read delay)
#   ./scenarios/cache-outage.sh --delay-ms 1000  break it with a different delay
#   ./scenarios/cache-outage.sh --revert         put everything back
#
# What it does:
#   1. Sets demo_settings.catalog_read_delay_ms in Postgres. The catalog
#      service runs pg_sleep for that long inside every Postgres read, so each
#      read really holds a database connection. Takes effect on the next read.
#   2. Scales the Valkey Deployment (sports-store-valkey) to 0 replicas. The
#      catalog service can't reach the cache, so it reads Postgres on every
#      request instead of about once per cache TTL. It keeps working:
#      pages get slower, they don't fail.
#   It measures home page response times before, after step 1 (cache still
#   hides the delay) and after step 2 (it doesn't).
#
#   The original delay and replica count are saved as annotations on the
#   Valkey Deployment, so --revert works from any machine. A `helm upgrade`
#   also brings Valkey back (replicas come from the chart), but leaves the
#   delay in Postgres; --revert does both.
#
# Env: CLUSTER_NAME, CLUSTER_PROVIDER, NAMESPACE, PF_PORT, BASE_URL (see scenarios/lib.sh)
# shellcheck source=lib.sh disable=SC2034,SC2153
source "$(dirname "$0")/lib.sh"

DELAY_MS=300
SAMPLES=${SAMPLES:-10}
ANN_REPLICAS="sports-store.demo/original-replicas"
ANN_DELAY="sports-store.demo/original-catalog-delay-ms"
MODE="break"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --revert) MODE=revert ;;
    --delay-ms) DELAY_MS=${2:?--delay-ms needs a value}; shift ;;
    *) die "usage: $0 [--delay-ms N | --revert]" ;;
  esac
  shift
done
[[ "$DELAY_MS" =~ ^[0-9]+$ ]] || die "--delay-ms must be a whole number of milliseconds"

require_app
k get deploy "$CACHE_DEPLOY" >/dev/null 2>&1 || die "Deployment $CACHE_DEPLOY not found in $KUBE_CONTEXT/$NAMESPACE"

annotation() { k get deploy "$CACHE_DEPLOY" -o jsonpath="{.metadata.annotations.${1//./\\.}}"; }
get_delay()  { psql_on "$(current_primary)" "SELECT catalog_read_delay_ms FROM demo_settings"; }
set_delay()  { psql_on "$(current_primary)" "UPDATE demo_settings SET catalog_read_delay_ms = $1" >/dev/null; }

# measure LABEL -> prints average and max home page time over $SAMPLES requests
measure() {
  local times=() t fails=0
  for _ in $(seq 1 "$SAMPLES"); do
    t=$(curl -s -o /dev/null -m "${HTTP_TIMEOUT:-15}" -w '%{http_code} %{time_total}' "$BASE_URL/" || true)
    if [[ "${t%% *}" == 200 ]]; then times+=("${t#* }"); else fails=$((fails + 1)); fi
  done
  if [[ ${#times[@]} -gt 0 ]]; then
    printf '%s\n' "${times[@]}" | awk -v label="$1" -v fails="$fails" '
      { s += $1; if ($1 > m) m = $1 }
      END { printf "    %-34s avg %4.0f ms   max %4.0f ms%s\n", label, s / NR * 1000, m * 1000,
            (fails ? "   (" fails " failed)" : "") }'
  else
    printf '    %-34s all %d requests failed\n' "$1" "$fails"
  fi
}

if [[ "$MODE" == revert ]]; then
  replicas=$(annotation "$ANN_REPLICAS")
  delay=$(annotation "$ANN_DELAY")
  [[ -n "$replicas" ]] || die "no saved state on Deployment $CACHE_DEPLOY; nothing to revert (or it was reverted already)"
  echo "==> Scaling $CACHE_DEPLOY back to $replicas replica(s)"
  k scale deploy "$CACHE_DEPLOY" --replicas="$replicas" >/dev/null
  k rollout status deploy "$CACHE_DEPLOY" --timeout=120s >/dev/null
  echo "==> Restoring catalog read delay to ${delay:-0} ms"
  set_delay "${delay:-0}"
  k annotate deploy "$CACHE_DEPLOY" "$ANN_REPLICAS-" "$ANN_DELAY-" >/dev/null
  echo "Reverted. The cache fills again on the next catalog read."
  exit 0
fi

[[ -z "$(annotation "$ANN_REPLICAS")" ]] || die "already broken (Deployment $CACHE_DEPLOY has saved state); run ${RUN_PREFIX}$0 --revert first"

ensure_base_url
orig_delay=$(get_delay)
orig_replicas=$(k get deploy "$CACHE_DEPLOY" -o jsonpath='{.spec.replicas}')
[[ "$orig_replicas" -gt 0 ]] || die "$CACHE_DEPLOY is already at 0 replicas"

echo "==> Saving current state on Deployment $CACHE_DEPLOY (replicas $orig_replicas, delay ${orig_delay} ms)"
k annotate deploy "$CACHE_DEPLOY" "$ANN_REPLICAS=$orig_replicas" "$ANN_DELAY=$orig_delay" >/dev/null

echo "==> Home page response time, $SAMPLES requests each"
measure "baseline"

echo "==> Setting the catalog's Postgres read delay to $DELAY_MS ms"
set_delay "$DELAY_MS"
measure "delay on, cache up"

echo "==> Scaling $CACHE_DEPLOY to 0 replicas (no cache)"
k scale deploy "$CACHE_DEPLOY" --replicas=0 >/dev/null
for _ in $(seq 1 60); do
  [[ -z "$(k get pods -l app.kubernetes.io/instance=sports-store,app.kubernetes.io/name=valkey -o name 2>/dev/null)" ]] && break
  sleep 1
done
measure "delay on, no cache"

cat <<EOF

Broken. Valkey is at 0 replicas and every catalog read waits $DELAY_MS ms in
Postgres. On the dashboard (Catalog & cache row): hit ratio drops to 0%, cache
reads show as "error", Postgres catalog reads/s and catalog latency jump, and
app latency follows.
Revert with: ${RUN_PREFIX}$0 --revert
EOF
