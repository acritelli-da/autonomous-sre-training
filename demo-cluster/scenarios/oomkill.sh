#!/usr/bin/env bash
# Failure scenario: one web app pod leaks memory until it is OOMKilled, over
# and over, while the other app pods keep serving.
#
# Usage:
#   ./scenarios/oomkill.sh                     break it (first Ready app pod, OOMKill ~30 s after the leak starts)
#   ./scenarios/oomkill.sh --pod NAME          pick the pod
#   ./scenarios/oomkill.sh --oom-seconds 120   break it with a slower leak
#   ./scenarios/oomkill.sh --revert            put everything back
#
# What it does:
#   Sets demo_settings.oomkill_pod to one app pod's name (and oomkill_seconds)
#   in Postgres. Every app pod reads that row at startup and every 30 seconds,
#   so it can take up to 30 s to notice. The named pod then allocates memory
#   steadily so it reaches its container memory limit (256Mi) about
#   oomkill_seconds later, and the kernel OOMKills it. The kubelet restarts
#   the container in the same pod, so the name still matches: the new
#   container leaks again, and after a few rounds the pod is in
#   CrashLoopBackOff. The other app pods ignore the setting and keep serving,
#   so the store stays up on reduced capacity.
#
#   The script waits until the target pod has been OOMKilled once and prints
#   when that happened. It keeps crashing until --revert.
#
#   The target pod and the original oomkill_seconds are saved as annotations
#   on the app Deployment, so --revert works from any machine. --revert clears
#   oomkill_pod and deletes the target pod, so the Deployment replaces it right
#   away instead of waiting out the CrashLoopBackOff back-off.
#
# Env: CLUSTER_NAME, CLUSTER_PROVIDER, NAMESPACE, PF_PORT, BASE_URL (see scenarios/lib.sh)
# shellcheck source=lib.sh disable=SC2034,SC2153
source "$(dirname "$0")/lib.sh"

OOM_SECONDS=30
TARGET=""
ANN_POD="sports-store.demo/oomkill-pod"
ANN_SECONDS="sports-store.demo/original-oomkill-seconds"
APP_PODS="app.kubernetes.io/name=$APP_SERVICE,app.kubernetes.io/component=web"
MODE="break"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --revert) MODE="revert" ;;
    --pod) TARGET=${2:?--pod needs a pod name}; shift ;;
    --oom-seconds) OOM_SECONDS=${2:?--oom-seconds needs a value}; shift ;;
    *) die "usage: $0 [--pod NAME] [--oom-seconds N] | --revert" ;;
  esac
  shift
done
[[ "$OOM_SECONDS" =~ ^[1-9][0-9]*$ ]] || die "--oom-seconds must be a whole number of seconds above 0"

require_app
k get deploy "$APP_SERVICE" >/dev/null 2>&1 || die "Deployment $APP_SERVICE not found in $KUBE_CONTEXT/$NAMESPACE"

annotation() { k get deploy "$APP_SERVICE" -o jsonpath="{.metadata.annotations.${1//./\\.}}"; }
settings()   { psql_on "$(current_primary)" "SELECT coalesce(nullif(oomkill_pod, ''), '-'), oomkill_seconds FROM demo_settings" | tr '|' ' '; }
set_oomkill() { psql_on "$(current_primary)" "UPDATE demo_settings SET oomkill_pod = '$1', oomkill_seconds = $2" >/dev/null; }

# pod_states -> "POD READY RESTARTS LAST_TERMINATION_REASON" per app pod,
# leaving out pods that are shutting down
pod_states() {
  k get pods -l "$APP_PODS" -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"|"}{.metadata.name}{" "}{.status.containerStatuses[0].ready}{" "}{.status.containerStatuses[0].restartCount}{" "}{.status.containerStatuses[0].lastState.terminated.reason}{"\n"}{end}' \
    | sed -n 's/^|//p'
}

if [[ "$MODE" == revert ]]; then
  target=$(annotation "$ANN_POD")
  seconds=$(annotation "$ANN_SECONDS")
  [[ -n "$target" ]] || die "no saved state on Deployment $APP_SERVICE; nothing to revert (or it was reverted already)"
  echo "==> Clearing oomkill_pod (was $target) and restoring oomkill_seconds to ${seconds:-30}"
  set_oomkill "" "${seconds:-30}"
  k annotate deploy "$APP_SERVICE" "$ANN_POD-" "$ANN_SECONDS-" >/dev/null
  if k get pod "$target" >/dev/null 2>&1; then
    echo "==> Deleting pod $target so the Deployment replaces it now (skips the CrashLoopBackOff back-off)"
    k delete pod "$target" --wait=false >/dev/null
  fi
  want=$(k get deploy "$APP_SERVICE" -o jsonpath='{.spec.replicas}')
  for _ in $(seq 1 60); do
    [[ "$(k get deploy "$APP_SERVICE" -o jsonpath='{.status.readyReplicas}')" == "$want" ]] \
      && ! k get pod "$target" >/dev/null 2>&1 && break
    sleep 2
  done
  k get pods -l "$APP_PODS"
  echo "Reverted."
  exit 0
fi

[[ -z "$(annotation "$ANN_POD")" ]] || die "already broken (Deployment $APP_SERVICE has saved state); run ${RUN_PREFIX}$0 --revert first"
read -r orig_pod orig_seconds <<<"$(settings)"
[[ -n "$orig_seconds" ]] || die "couldn't read demo_settings.oomkill_pod (is the app on a version with the OOMKill scenario?)"
[[ "$orig_pod" == "-" ]] || die "demo_settings.oomkill_pod is already set ($orig_pod); clear it first"

pod_states >"$SCENARIO_TMP/pods"
if [[ -z "$TARGET" ]]; then
  TARGET=$(awk '$2 == "true" {print $1}' "$SCENARIO_TMP/pods" | sort | head -1)
  [[ -n "$TARGET" ]] || die "no Ready app pod found ($APP_PODS)"
fi
base=$(awk -v p="$TARGET" '$1 == p {print $3}' "$SCENARIO_TMP/pods")
[[ -n "$base" ]] || die "pod $TARGET is not a running app pod in $KUBE_CONTEXT/$NAMESPACE"
total=$(wc -l <"$SCENARIO_TMP/pods" | tr -d ' ')
(( total > 1 )) || info "only one app pod: the store goes down while it is crashing"

echo "==> Saving state on Deployment $APP_SERVICE (target $TARGET, original oomkill_seconds $orig_seconds)"
k annotate deploy "$APP_SERVICE" "$ANN_POD=$TARGET" "$ANN_SECONDS=$orig_seconds" >/dev/null

echo "==> Setting oomkill_pod = $TARGET: OOMKill expected ~${OOM_SECONDS} s after it picks it up (within 30 s)"
set_oomkill "$TARGET" "$OOM_SECONDS"
start=$SECONDS

deadline=$(( OOM_SECONDS * 2 + 90 ))   # + up to 30 s for the pod to notice
restarted=""
while (( SECONDS - start < deadline )); do
  read -r _ _ restarts reason < <(pod_states | awk -v p="$TARGET" '$1 == p')
  if [[ -n "${restarts:-}" ]] && (( restarts > base )); then
    restarted=$(( SECONDS - start ))
    printf '    %-40s restarted after %3d s (last state: %s)\n' "$TARGET" "$restarted" "${reason:-unknown}"
    break
  fi
  sleep 2
done

echo
k get pods -l "$APP_PODS"
if [[ -z "$restarted" ]]; then
  echo
  echo "${C_BAD}$TARGET didn't restart within ${deadline} s.${C_0} Check: kubectl --context $KUBE_CONTEXT -n $NAMESPACE logs $TARGET | grep 'memory leak'"
fi

cat <<EOF

Broken. demo_settings.oomkill_pod = $TARGET, so that pod's container leaks
again after each restart and is OOMKilled about ${OOM_SECONDS} s later. After a
few rounds it shows CrashLoopBackOff and stays down longer each time (the
kubelet's back-off doubles up to 5 minutes). The other app pods keep serving.
On the dashboard (Pods & memory): $TARGET's memory line climbs to the 100% line
and drops, "OOMKills" and "Pods crash-looping" count up, and App pods ready drops
by one. Prometheus alerts: SportsStoreMemoryNearLimit just before each kill,
SportsStoreContainerOOMKilled after it, and SportsStorePodCrashLooping once the
pod has been in CrashLoopBackOff for a minute.
Revert with: ${RUN_PREFIX}$0 --revert
EOF
