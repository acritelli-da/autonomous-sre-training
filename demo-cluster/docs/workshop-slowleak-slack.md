# Workshop: From a slow leak to alerts in Slack

In this lab you make the store's catalog service leak memory with the `slow-leak.sh` failure scenario and follow what reaches Slack. For about six minutes nothing fails, so K8sGPT has nothing to report. A trend alert from Prometheus notices the leak minutes before the crash; K8sGPT posts its diagnosis only once the catalog is crash-looping, after the second OOMKill, about 12 minutes in. Perses shows the climb the whole time. Plan about 15 minutes, or use `--oom-seconds 180` for a lab half as long.

## Before you start

You need the demo cluster running with Slack and an LLM turned on. Run every command from `demo-cluster/`. If you just did the [OOMKill lab](workshop-oomkill-slack.md), the same setup works.

- [ ] `.env` has `SLACK_WEBHOOK_URL` set to the webhook for your channel (this guide calls it `#incidents-demo`)
- [ ] `./scripts/check-slack.sh` prints `OK: Slack webhook accepted the test message`
- [ ] The LLM answers. For LM Studio: `curl -s localhost:1234/v1/models` lists `gemma-3-1b-it`. If not, run `lms server start --port 1234 --bind 0.0.0.0` (see [lm-studio.md](lm-studio.md))
- [ ] `./scripts/up.sh` has run since you set Slack and the LLM. Its summary says `AI explanations: on` and `Slack: on`
- [ ] Start clean, so an earlier failure doesn't mix in: `./scripts/soft-reset.sh`. It also reverts any failure scenario that is still active
- [ ] All demo pods are healthy: `./scripts/check-pods.sh demo-apps` prints `all pods healthy in demo-apps`

## Step 1: Open Slack (and Perses, if you like)

Open `#incidents-demo` and scroll to the bottom. Everything after your `check-slack.sh` test post comes from this lab.

Optional: open the Perses dashboard at <http://localhost:8080/projects/demo-cluster/dashboards/demo-cluster-overview> (no login) next to it and scroll to the **Pods & memory** row. In this lab Perses is worth a look: *Memory per pod — % of limit* shows the leak from its first minute.

## Step 2: Start the leak

Run:

```bash
./scenarios/slow-leak.sh
```

The script turns the leak on, then prints both catalog pods' memory as a share of their limit every 10 seconds, with any memory alert that is firing. It stops when the near-limit warning fires (Step 4), so keep the terminal in view.

What happens:

1. The script sets `catalog_leak_enabled` in the store's `demo_settings` table in Postgres.
2. Both catalog pods read the table at startup and every 30 seconds. Each starts allocating memory at a steady rate, about 20 MiB a minute, sized to reach its 128 MiB limit about 6 minutes later.
3. The setting stays on, so after each OOMKill the catalog restarts and leaks again.

`--oom-seconds 120` makes the leak faster, for a shorter lab.

## Step 3: The quiet phase — memory climbs, nothing fails

For the first few minutes the catalog keeps answering, every pod is Ready and nothing reaches Slack. That is the point of this lab: the leak is real, but nothing has failed yet, so K8sGPT, which looks for failing pods, has nothing to report.

The script's output looks like this (pod suffixes differ):

```
==> Catalog memory (% of its limit), every 10 s
    T+  0s   f6fz4   2%  rb285   4%   alerts: none
    T+ 61s   f6fz4  19%  rb285  18%   alerts: none
    T+122s   f6fz4  33%  rb285  35%   alerts: none
    T+184s   f6fz4  49%  rb285  52%   alerts: none
    T+204s   f6fz4  53%  rb285  55%   alerts: MemoryGrowing
```

Ask the group: which signal would you need to catch this before it crashes?

(The script's leak-pickup line can say `T+20s` or so: the pods read the setting every 30 seconds, and Prometheus reports the change a little later still.)

## Step 4: The early warning

About three and a half minutes in, with memory a little over half the limit, Prometheus fires `SportsStoreMemoryGrowing`. The rule (in the store's Helm chart) uses `predict_linear` over the last 3 minutes of memory: it fires when a container above 40% of its limit is on track to reach the limit within 10 minutes. Alertmanager sends it to Slack through `slack-relay`, once per catalog pod:

```
[alertmanager] SportsStoreMemoryGrowing: demo-apps/sports-store-catalog-564c5fd497-f6fz4
catalog in sports-store-catalog-564c5fd497-f6fz4 will run out of memory within 10 minutes
Memory of the catalog container in demo-apps/sports-store-catalog-564c5fd497-f6fz4 has grown steadily for the last 3 minutes; at that rate it reaches its memory limit within 10 minutes.
```

About a minute and a half later, at 80% of the limit, `SportsStoreMemoryNearLimit` fires too (in Prometheus, not Slack). The script stops there and says how long is left before the OOMKill, usually a minute or so.

**Check yourself:** at this point the channel has the two `SportsStoreMemoryGrowing` posts and nothing from K8sGPT.

## Step 5: The OOMKill and the K8sGPT alert in Slack

About 6 minutes after the start, the catalog containers hit 128 MiB and the kernel kills them. Then:

1. **Within seconds: Prometheus.** `SportsStoreContainerOOMKilled` fires for each catalog pod, and Slack gets one post per pod:

   ```
   [alertmanager] SportsStoreContainerOOMKilled: demo-apps/sports-store-catalog-564c5fd497-f6fz4
   catalog in sports-store-catalog-564c5fd497-f6fz4 was OOMKilled
   ```

2. **About 6 minutes later: the cycle again.** The restarted catalog containers read the setting and leak again over the same 6 minutes, so `SportsStoreMemoryGrowing` fires (and posts) a second time about 3.5 minutes into the cycle: each cycle is a new warning.

3. **After the second OOMKill, about 12 minutes in: K8sGPT.** The kubelet now waits before restarting the container, so the pod shows CrashLoopBackOff, and K8sGPT's Pod analyzer writes a Result. With an LLM, the Result has an explanation, and the operator posts it through `slack-relay`. The two catalog pods crash a few seconds apart, so K8sGPT may catch only one of them in CrashLoopBackOff:

   ```
   [k8sgpt-sample] K8sGPT analysis of the Pod demo-apps/sports-store-catalog-564c5fd497-f6fz4
   Report
   Error: OOMKilled container=catalog pod=…
   Solution: 1. Check resource limits for the pod … 2. Increase memory allocation …
   ```

Each restart takes the catalog down for a few seconds; when both pods are down at once, the store's home page fails (it gets its product list from the catalog). Checkout doesn't use the catalog and keeps working.

The Results are in the cluster too:

```bash
kubectl --context kind-demo-cluster -n k8sgpt-system get results \
  -o custom-columns='OBJECT:.spec.name,ERROR:.spec.error[0].text'
```

**Check yourself:** by the time K8sGPT posts, the channel has two `SportsStoreMemoryGrowing` posts per catalog pod and one `SportsStoreContainerOOMKilled` post per pod. The first trend alert reached Slack about 2.5 minutes before the first OOMKill; K8sGPT's post came about 6 minutes after it. Which one would you rather have been paged by?

## Step 6 (optional): See the leak in Perses

| Panel | What you see |
| --- | --- |
| Memory per pod — % of limit (Pods & memory) | Both catalog pods climb in a straight line toward the red 100% line, then drop at the OOMKill and climb again |
| Catalog saturation | Unchanged: the leak isn't in the cache or the connections |
| OOMKills (last 15m), Pods crash-looping | Count up after the first OOMKill |
| Catalog pods ready (Overview) | Drops while the catalog restarts |
| App errors — % | Rises while no catalog pod is up: the home page fails |

## Step 7: Undo the failure and reset

```bash
./scenarios/slow-leak.sh --revert
```

It turns the leak off and restarts the catalog, so its memory is back at baseline, and prints `Reverted.` For a clean dashboard as well, run `./scripts/soft-reset.sh`.

## Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| `already broken (Deployment sports-store-catalog has saved state)` | The scenario is still active from an earlier run | `./scenarios/slow-leak.sh --revert`, then start again |
| `can't query Prometheus ... through the API server` | Prometheus isn't running yet | `kubectl --context kind-demo-cluster -n monitoring get pods`; re-run `./scripts/up.sh` |
| No `SportsStoreMemoryGrowing` post | Slack was off when `up.sh` ran, or the leak is too fast (under about 2 minutes, the alert's 1-minute wait outlasts it) | Re-run `./scripts/up.sh`; use the default speed |
| No K8sGPT post after the first OOMKill | The catalog isn't in CrashLoopBackOff yet: that takes a second OOMKill, about 6 minutes later | Wait; check `kubectl --context kind-demo-cluster -n demo-apps get pods` |
| The post has an empty Report | K8sGPT can't reach the LLM | Start the LLM server, then `kubectl --context kind-demo-cluster -n k8sgpt-system rollout restart deploy/k8sgpt-operator-controller-manager deploy/k8sgpt-sample` |
| `zsh: no such file or directory: ./scenarios/…` | You are not in `demo-cluster/` | `cd demo-cluster` first |
