# Workshop: From OOMKill to a K8sGPT alert in Slack

In this lab you OOMKill one of the store's two web app pods with the `oomkill.sh` failure scenario and follow the alerts to Slack. Prometheus posts the OOMKill seconds after it happens; a few minutes later, once the pod is in CrashLoopBackOff, K8sGPT posts its diagnosis with an LLM explanation. The other web app pod keeps serving, so the store stays up. Perses is the view on the side: it shows the same failure as graphs.

## Before you start

You need the demo cluster running with Slack and an LLM turned on. Run every command from `demo-cluster/`.

- [ ] `.env` has `SLACK_WEBHOOK_URL` set to the webhook for your channel (this guide calls it `#incidents-demo`)
- [ ] `./scripts/check-slack.sh` prints `OK: Slack webhook accepted the test message`, and the test message shows in the channel
- [ ] The LLM answers. For LM Studio: `curl -s localhost:1234/v1/models` lists `gemma-3-1b-it`. If not, run `lms server start --port 1234 --bind 0.0.0.0` (see [lm-studio.md](lm-studio.md))
- [ ] `./scripts/up.sh` has run since you set Slack and the LLM. Its summary says `AI explanations: on` and `Slack: on`
- [ ] Start clean, so earlier posts and restarts don't mix in: `./scripts/soft-reset.sh`
- [ ] All demo pods are healthy: `./scripts/check-pods.sh demo-apps` prints `all pods healthy in demo-apps`

Without an LLM, K8sGPT still posts, but the Report in Slack has no explanation.

## Step 1: Open Slack (and Perses, if you like)

Open `#incidents-demo` and scroll to the bottom. The last message should be the test post from `check-slack.sh`. Everything after it comes from this lab.

Optional: open the Perses dashboard at <http://localhost:8080/projects/demo-cluster/dashboards/demo-cluster-overview> (no login) next to it. Healthy means *App pods ready* = 2, *Catalog pods ready* = 2 and a Composite Health Score of 100. Scroll to the **Pods & memory** row: *OOMKills (last 15m)* and *Pods crash-looping* are 0, green.

## Step 2: Run the failure scenario

Run:

```bash
./scenarios/oomkill.sh
```

The script picks the first Ready web app pod, prints its name, and waits until that pod has been OOMKilled once, usually 30 to 60 seconds. It then prints the pods, and returns.

What happens:

1. The script sets `oomkill_pod` in the store's `demo_settings` table in Postgres to that pod's name.
2. Every web app pod reads the table at startup and every 30 seconds. The named pod starts allocating memory at a steady rate, sized to reach its 256 MiB limit about 30 seconds later.
3. The kernel kills the container (OOMKilled, exit code 137). The kubelet restarts it in the same pod, so the pod name doesn't change.
4. The new container reads the table, finds its own name, and leaks again. After a few restarts the kubelet waits longer between them, up to 5 minutes. The pod then shows `CrashLoopBackOff`.

The other web app pod never matches the name, so it keeps serving every request. `--oom-seconds 120` makes the leak slower; `--pod NAME` picks the pod.

## Step 3: Watch the alerts arrive in Slack

Two posts arrive, from two different layers.

**First, within seconds of the OOMKill: Prometheus.** The store's Helm chart has an alert rule, `SportsStoreContainerOOMKilled`, that fires as soon as kube-state-metrics reports a container restarted after an OOMKill. Alertmanager sends it to `slack-relay`, which posts it:

```
[alertmanager] SportsStoreContainerOOMKilled: demo-apps/sports-store-6ff89b4f46-krmmv
web in sports-store-6ff89b4f46-krmmv was OOMKilled
The web container in demo-apps/sports-store-6ff89b4f46-krmmv went over its memory limit and was killed by the kernel in the last 10 minutes.
```

It says that an OOMKill happened. It stays firing while the pod keeps crashing, so it is posted once.

**Then, about two minutes later: K8sGPT.** How it gets there:

1. K8sGPT scans the `demo-apps` Pods about every 30 seconds. Once the pod is in CrashLoopBackOff, its Pod analyzer writes a Result in `k8sgpt-system`.
2. K8sGPT sends the error to the LLM, which adds an explanation and suggested fixes.
3. The K8sGPT operator posts the Result to Slack through `slack-relay`. The relay forwards the first post per pod and drops repeats while the fault stays live.

The post looks like this. The wording of the Solution changes from run to run, because the LLM writes it:

```
[k8sgpt-sample] K8sGPT analysis of the Pod demo-apps/sports-store-6ff89b4f46-krmmv
Report
Error: OOMKilled container=web pod=VVhPd0lqOik1R208RixfYWFOLUUiJXVLbDRbcEE.
Solution:
1. Check resource limits for the pod (CPU & Memory).
2. Increase memory allocation if needed.
3. Optimize application code to reduce resource consumption.
```

The Result behind the post is in the cluster too:

```bash
kubectl --context kind-demo-cluster -n k8sgpt-system get results \
  -o custom-columns='OBJECT:.spec.name,ERROR:.spec.error[0].text'
```

K8sGPT anonymizes names before it calls the LLM, so the explanation may show a pod name as random letters. The headline always has the real name.

**Check yourself:** after 5 minutes the channel has one Alertmanager post and one K8sGPT post for the same pod, both naming the `web` container. The other web app pod isn't mentioned.

## Step 4 (optional): See the same failure in Perses

Perses shows the failure as graphs but doesn't explain it. With the dashboard open, you should see these within a few minutes:

| Panel | What you see |
| --- | --- |
| Memory per pod — % of limit (Pods & memory) | The targeted pod's line climbs to the red 100% line, drops at each OOMKill, and climbs again |
| OOMKills (last 15m) | Counts up with each kill; red from 1 |
| Pods crash-looping | 0 → 1, red |
| App pods ready (Overview) | 2 → 1, yellow |
| Composite Health Score | Drops by 20 for the OOMKill (and by 20 more while a pod is missing) |
| App errors — % | Stays near 0: the other pod serves every request |

## Step 5: Undo the failure and reset

Undo the failure scenario when you are done. Left running, it keeps killing the pod.

```bash
./scenarios/oomkill.sh --revert
```

It clears `oomkill_pod` and deletes the crash-looping pod, so the Deployment replaces it right away instead of waiting out the restart back-off. It prints the pods and `Reverted.`

To get a clean dashboard as well, run `./scripts/soft-reset.sh`. It reverts every active failure scenario, replaces the app pods and restarts Prometheus, so the graphs start flat. It also clears K8sGPT's Results.

You are done when no new posts arrive in `#incidents-demo` and the dashboard's Overview row is green again.

## Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| `already broken (Deployment sports-store has saved state)` | The scenario is still active from an earlier run | `./scenarios/oomkill.sh --revert`, then start again |
| The script says the pod didn't restart in time | The pod hadn't read the setting yet, or the leak couldn't start | `kubectl --context kind-demo-cluster -n demo-apps logs <pod> \| grep 'memory leak'` |
| No K8sGPT post after 5 minutes | Slack was off when `up.sh` ran, or the pod isn't in CrashLoopBackOff yet | Check `.env`, run `./scripts/up.sh`, then `kubectl --context kind-demo-cluster -n k8sgpt-system logs deploy/slack-relay` |
| No Alertmanager post | Slack was off when `up.sh` ran (the route is only added with Slack on) | Re-run `./scripts/up.sh` |
| `check-slack.sh` prints `FAIL` | The webhook URL is wrong or was revoked | Create a new webhook and update `SLACK_WEBHOOK_URL` in `.env` |
| The post has an empty Report | K8sGPT can't reach the LLM (for LM Studio: `connection refused` on port 1234) | Start the LLM server, then restart K8sGPT: `kubectl --context kind-demo-cluster -n k8sgpt-system rollout restart deploy/k8sgpt-operator-controller-manager deploy/k8sgpt-sample` |
| The same pod is posted again later | The failure ran long enough for K8sGPT to repeat its post after the relay's 10-minute quiet window | Undo it when you finish the lab (Step 5) |
| `zsh: no such file or directory: ./scenarios/…` | You are not in `demo-cluster/` | `cd demo-cluster` first |
