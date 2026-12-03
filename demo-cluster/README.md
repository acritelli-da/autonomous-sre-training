# demo-cluster

The workshop cluster: a local kind (or k3d) cluster running a small online
store (the sports-store app, with its own Postgres cluster, cache and load
generator), Prometheus and Perses, the K8sGPT operator and the watcher. You
break the store on purpose with a failure scenario and compare what the
dashboard, the alerts, K8sGPT and the watcher each see.

Prerequisites and a short quickstart are in the
[top-level README](../README.md#prerequisites). This page is the full guide.
Run every command from this directory (`demo-cluster/`).

## What runs in the cluster

![Topology: Perses, Prometheus, kube-state-metrics and Alertmanager in monitoring; the sports-store app (load generator, web app, catalog, Valkey, PgBouncer, CloudNativePG Postgres) in demo-apps; K8sGPT, the watcher, Results and slack-relay in k8sgpt-system; the CloudNativePG operator in cnpg-system; you, Slack and an optional LLM outside the cluster](docs/topology.svg)

The same, as text, with memory limits:

```
Your laptop (Docker or Podman)
┌──────────────────────────────────────────────────────────────────────────────┐
│ kind or k3d cluster "demo-cluster" (one node)                                │
│                                                                              │
│ namespace demo-apps: the sports-store app (Helm release sports-store)        │
│   sports-store           Go web app, 2 pods   limit 256Mi   shop + checkout  │
│   sports-store-catalog   Go, 2 pods           limit 128Mi   product list     │
│   sports-store-valkey    Valkey, 1 pod                      catalog cache    │
│   sports-store-db-pooler-rw  PgBouncer, 2 pods              -> primary       │
│   sports-store-db-1..3   Postgres 17 (CloudNativePG): 1 primary, 2 replicas  │
│   sports-store-loadgen   curl shoppers                      ~25 req/s        │
│         │                                                                    │
│         │ pod status, events, ConfigMaps                                     │
│         ▼                                                                    │
│ namespace k8sgpt-system                                                      │
│   K8sGPT operator + k8sgpt-sample   scans demo-apps Pods about every 30s     │
│   k8s-watcher (CM lane)             watches labelled ConfigMaps              │
│   Results (results.core.k8sgpt.ai)  written by both                          │
│   slack-relay, slack-probe          only with SLACK_WEBHOOK_URL              │
│                                     (relay posts K8sGPT, watcher and         │
│                                     Alertmanager findings)                   │
│                                                                              │
│ namespace monitoring                                                         │
│   kube-prometheus-stack: Prometheus (5s scrape, 6h retention),               │
│   Alertmanager, kube-state-metrics, node-exporter                            │
│   Perses (dashboards)                                                        │
│                                                                              │
│ namespace cnpg-system                                                        │
│   CloudNativePG operator: runs the Postgres cluster and its failover         │
│                                                                              │
│ namespace kube-system                                                        │
│   metrics-server (kubectl top)                                               │
└──────────────────────────────────────────────────────────────────────────────┘
      │ kubectl port-forward     │ HTTPS, optional            │ HTTPS, optional
      ▼                          ▼                            ▼
  localhost:8080 Perses      LLM API (OpenAI-compatible,    Slack incoming
  localhost:8081 the store   or a model on your laptop)     webhook
```

The sports-store app on its own, from the clients through its services, cache
and database:

![Summit Sports application topology: the browser and load generator call the sports-store web app; the web app calls the catalog service for the home page and PgBouncer for carts and checkout; the catalog reads a Valkey cache (5s TTL) and falls back to PgBouncer on a miss; PgBouncer routes to the CloudNativePG primary, which streams WAL synchronously to two hot-standby replicas](docs/app-topology.svg)

- **sports-store** (Go) is the store: a product grid, a Postgres-backed cart
  and a checkout that writes orders. Its source and Helm chart are in
  [`apps/sports-store`](apps/sports-store). It reads its runtime settings from
  the `sports-store-config` ConfigMap and from a `demo_settings` table in
  Postgres, which is how the failure scenarios break it without changing its
  code.
- **sports-store-catalog** (the same image) serves the home page's product
  list from Valkey, and reads Postgres on a cache miss.
- **Postgres** runs as a CloudNativePG cluster: one primary and two replicas
  with synchronous replication, behind a PgBouncer pooler that always points
  at the current primary.
- **sports-store-loadgen** runs curl shoppers that browse, fill carts and
  check out, so every panel has data.
- Every part of the app except the load generator has Prometheus metrics,
  and the chart ships its own
  alert rules ([`apps/sports-store/chart/templates/alerts.yaml`](apps/sports-store/chart/templates/alerts.yaml)):
  `SportsStoreMemoryGrowing` (memory climbing toward the limit),
  `SportsStoreMemoryNearLimit`, `SportsStoreContainerOOMKilled` and
  `SportsStorePodCrashLooping`. CloudNativePG's chart adds its own Postgres
  alerts.
- **K8sGPT** runs its Pod analyzer on the `demo-apps` namespace only and writes
  one Result per problem it finds, Postgres pods included. It deletes a Result
  once the problem is gone. With an LLM it adds an explanation; with Slack it
  posts each new Result.
- **The watcher** (`k8s-watcher`, built from [`../k8s-watcher`](../k8s-watcher)
  and installed from [`../charts/k8s-watcher`](../charts/k8s-watcher)) writes a Result
  when a ConfigMap labelled `k8sgpt-detection-pack.io/critical=true` changes,
  in any namespace. The store's `sports-store-config` carries that label. Its
  EV lane (Kubernetes Warning events) is off in this demo.
  [`../k8s-watcher/README.md`](../k8s-watcher/README.md) has the details.

The data path during an OOMKill:

```
./scenarios/oomkill.sh
    │  sets demo_settings.oomkill_pod = <one web app pod> in Postgres
    ▼
that sports-store pod ── allocates memory past its 256Mi limit ──► the kernel OOMKills it
    │  the kubelet restarts it in place; the new container leaks again;
    │  after a few restarts: CrashLoopBackOff (the other pod keeps serving)
    ├──────────────────────────────────────────────┐
    ▼                                              ▼
K8sGPT Pod analyzer (next scan,                Prometheus alert SportsStoreContainerOOMKilled
after CrashLoopBackOff) ──► Result             (seconds after the first OOMKill)
    │  with an LLM: an explanation in              │
    │  spec.details                                ▼
    │                                          Alertmanager
    ▼                                              │
with Slack: slack-relay ◄──────────────────────────┘
    │  K8sGPT repeats are dropped until the object is quiet for 10 minutes
    ▼
your channel
```

## Setup

```bash
cp .env.example .env    # optional
./scripts/up.sh         # or `make up` from the repository root
```

### Settings

`.env` is optional and gitignored. Without it, `up.sh` builds the whole demo:
K8sGPT writes Results without AI explanations and nothing goes to Slack.

| `.env` key | Default | Meaning |
|---|---|---|
| `CONTAINER_PLATFORM` | docker | The container platform to use. Accepts `docker` or `podman`. |
| `LLM_API_KEY` | empty | Empty: no AI explanations. Set it to turn them on. |
| `K8SGPT_BACKEND` | `openai` | K8sGPT AI backend. `openai` also covers every OpenAI-compatible API. |
| `K8SGPT_MODEL` | `gpt-4o-mini` (`gpt-oss:20b` with `K8SGPT_LOCAL=true`) | Model name. |
| `K8SGPT_BASE_URL` | empty: the backend's own endpoint (`http://host.docker.internal:11434/v1` with `K8SGPT_LOCAL=true`) | API endpoint. |
| `K8SGPT_LOCAL` | `false` | `true`: use a model served on your machine. No key needed (`LLM_API_KEY` is ignored); the backend is always `openai`, and `K8SGPT_BASE_URL` must be a local or private address. |
| `SLACK_WEBHOOK_URL` | empty | Empty: no Slack. |

These are read from your shell, not from `.env`:

| Variable | Default | Meaning |
|---|---|---|
| `CLUSTER_NAME` | `demo-cluster` | The cluster every script acts on, through the context `<provider>-<name>`. |
| `CLUSTER_PROVIDER` | `kind` | `kind` or `k3d`. See [Using k3d instead of kind](#using-k3d-instead-of-kind). |
| `PERSES_PORT` | `8080` | Local port for the Perses port-forward. |
| `ENV_FILE` | `demo-cluster/.env` | Settings file. A missing default file is fine; a missing file you named is an error. A relative path is relative to your current directory. |
| `KIND_NODE_IMAGE` | the pinned `kindest/node:v1.37.0` | Node image for a new cluster. Set it empty to use your kind version's default. |

To run a second demo cluster next to the first, give it its own name and
Perses port, and use the same prefix for every script you run against it:

```bash
CLUSTER_NAME=demo-2 PERSES_PORT=8090 ./scripts/up.sh
CLUSTER_NAME=demo-2 ./scenarios/oomkill.sh
```

### Using k3d instead of kind

With `CLUSTER_PROVIDER=k3d`, the scripts act on the
[k3d](https://k3d.io) cluster `$CLUSTER_NAME` through the context
`k3d-$CLUSTER_NAME`, with the same safety check as for kind. You need k3d
instead of kind; tested with k3d v5.9.0 (k3s v1.35.5).

- `up.sh` reuses the cluster if it exists, or creates it with a single node,
  as with kind. `KIND_NODE_IMAGE` is ignored.
- Local images are loaded with `k3d image import`.
- k3s ships its own metrics-server, so `up.sh` waits for it instead of
  installing the upstream one.
- `down.sh` and `reset.sh` delete the cluster with `k3d cluster delete`.
- With `K8SGPT_LOCAL=true`, set `K8SGPT_BASE_URL=http://host.k3d.internal:11434/v1`
  in `.env`: that is the name k3d gives your machine inside its nodes.

Use the same prefix for every script. `up.sh` reuses a k3d cluster of that
name if one exists, and `down.sh` and `reset.sh` delete it, so give the demo
its own name rather than pointing `CLUSTER_NAME` at a cluster you want to
keep:

```bash
CLUSTER_PROVIDER=k3d ./scripts/up.sh
CLUSTER_PROVIDER=k3d ./scenarios/oomkill.sh
kubectl --context k3d-demo-cluster -n k8sgpt-system get results
```

### What up.sh does

It runs these steps in order, each with its own log file:

1. **kind cluster** (or **k3d cluster**): creates `demo-cluster` (or reuses it).
2. **namespaces**: `demo-apps`, `monitoring`, `k8sgpt-system`.
3. **metrics-server**, for `kubectl top`.
4. **build + load app image**: `localhost/sports-store:demo` (one image with
   the web app and the catalog service), built from
   [`apps/sports-store`](apps/sports-store) and loaded into the cluster's node.
5. **kube-prometheus-stack** (Prometheus, Alertmanager, kube-state-metrics,
   node-exporter), with [`helm/prometheus-stack-values.yaml`](helm/prometheus-stack-values.yaml).
   Prometheus picks up every ServiceMonitor, PodMonitor and alert rule in
   the cluster. Its bundled dashboard UI is off.
6. **Perses**, from the `perses` chart with
   [`helm/perses-values.yaml`](helm/perses-values.yaml).
7. **Perses dashboard**: the `.yaml` and `.json` files in [`perses/`](perses),
   as a ConfigMap in `monitoring` that the Perses sidecar loads. The step
   waits until Perses has reloaded the dashboard and fails on a provisioning
   error.
8. **CloudNativePG operator**, in `cnpg-system`.
9. **sports-store app + Postgres**: installs the `sports-store` Helm release
   ([`apps/sports-store/chart`](apps/sports-store/chart), with
   [`helm/sports-store-values.yaml`](helm/sports-store-values.yaml)) into
   `demo-apps`, then waits for the Postgres cluster and every Deployment. Its
   chart dependencies (the CloudNativePG `cluster` chart and the Valkey chart)
   are fetched with `helm dependency build`, which adds the `cnpg` and
   `valkey` chart repositories to your Helm configuration. On a re-run it
   restarts the app's pods so they run the freshly built image.
10. **K8sGPT operator**.
11. **Slack relay + probe**, or with Slack off, removal of what an earlier run
    with Slack left behind.
12. **K8sGPT CR + LLM secret**: renders
    [`manifests/k8sgpt/k8sgpt-cr.yaml`](manifests/k8sgpt/k8sgpt-cr.yaml) from
    your settings, applies it, and restarts the operator.
13. **watcher**: builds `localhost/k8s-watcher:dev` from `../k8s-watcher`, loads it
    into the cluster's node and installs the `k8s-watcher` release in
    `k8sgpt-system` with [`helm/watcher-values.yaml`](helm/watcher-values.yaml).
14. **pod smoke-test**: fails if a pod in the demo's namespaces is stuck
    (ImagePullBackOff, CrashLoopBackOff, long Pending).
15. **Perses port-forward**: optional. If it fails, `up.sh` prints `WARN` and
    finishes anyway.

When a required step fails, `up.sh` prints `FAIL`, the log path and the last
20 lines of the log, and stops. Logs go to
`.run/<cluster>/up-<timestamp>/NN-<step>.log`, next to the rendered
`k8sgpt-cr.yaml`. Fix the cause and run `./scripts/up.sh` again; it is
idempotent.

At the end, `up.sh` prints whether AI explanations and Slack are on, and the
commands to verify, open the store, run the failure scenarios, read Results,
open Perses and tear down.

### Your kubectl context

Every script acts only on the cluster `$CLUSTER_NAME`: kubectl and helm
calls name the context `<provider>-$CLUSTER_NAME` (`kind-demo-cluster` by
default, `k3d-demo-cluster` with [k3d](#using-k3d-instead-of-kind)), and
before changing anything the scripts check that the cluster exists and that
this context points at it. Your current context is never used. One thing
comes from the cluster tool itself: creating the cluster (the first `up.sh`
run) switches your current context to that one.

The commands on this page name the context too. For a shorter version:

```bash
alias kd='kubectl --context kind-demo-cluster'
```

## Open the store

`up.sh` doesn't port-forward the store. To browse it, run this in a terminal
of its own and open <http://localhost:8081>:

```bash
kubectl --context kind-demo-cluster -n demo-apps port-forward svc/sports-store 8081:80
```

The load generator keeps shopping in the background, so stock goes down and
orders come in whether or not you click around.

## Failure scenarios

Each failure scenario in [`scenarios/`](scenarios) breaks the store in one
specific way and stays broken until you run it again with `--revert`. Each
saves what it changed (as annotations on the object it touched), so
`--revert` works from any terminal, and refuses to break the store twice.
`./scripts/soft-reset.sh` reverts every active scenario at once.

| Scenario | What breaks | Who notices |
|---|---|---|
| [`oomkill.sh`](#1-oomkill-one-web-app-pod) | One web app pod is OOMKilled again and again | Alert in seconds; K8sGPT once the pod is in CrashLoopBackOff |
| [`slow-leak.sh`](#2-slow-memory-leak-catalog-service) | The catalog service leaks memory for about 6 minutes, then is OOMKilled, and again every 6 minutes | Dashboard and an early-warning alert minutes before the OOMKill; K8sGPT only after the second one |
| [`bad-config.sh`](#3-bad-config-push-configmap-change) | A bad value in the app's ConfigMap; some home pages fail | The watcher (the ConfigMap changed) and the dashboard; K8sGPT stays silent |
| [`cache-outage.sh`](#4-cache-outage) | Slow Postgres reads with the cache gone | The dashboard only |
| [`bad-db-secret.sh`](#5-database-password-rotation) | The database password changes under the running app; the store goes down | The dashboard; K8sGPT once the pods stop being Ready (it reports the symptom, not the cause) |

Scenario-specific settings are flags (`--help` isn't one; the header of each
script lists them). All of them act on `demo-apps` in the demo cluster only.

### 1. OOMKill (one web app pod)

```bash
./scenarios/oomkill.sh
```

It sets `demo_settings.oomkill_pod` in Postgres to the name of one web app
pod. Every app pod reads that row at startup and every 30 seconds; the named
pod then allocates memory steadily so it goes past its 256Mi limit about 30
seconds later (`--oom-seconds N` changes that), and the kernel OOMKills it.
The kubelet restarts the container in the same pod, so the name still
matches: the new container leaks again, and after a few rounds the pod is in
CrashLoopBackOff. The other web app pod ignores the setting, so the store
stays up on half its capacity. The script waits for the first OOMKill (under
a minute) and prints it.

- **Dashboard (Pods & memory):** the pod's line in *Memory per pod* climbs to
  the 100% line and drops, *OOMKills (last 15m)* and *Pods crash-looping* count
  up, *App pods ready* drops to 1, and the Composite Health Score drops.
- **Alerts:** `SportsStoreContainerOOMKilled` fires seconds after the first
  OOMKill; with Slack it is the first post. `SportsStoreMemoryNearLimit` and
  `SportsStorePodCrashLooping` fire too (Prometheus only, not Slack).
- **K8sGPT:** within a few minutes, once the pod is in CrashLoopBackOff, a
  Result for it:

  ```bash
  kubectl --context kind-demo-cluster -n k8sgpt-system get results
  kubectl --context kind-demo-cluster -n k8sgpt-system get results \
    -o custom-columns='NAME:.metadata.name,KIND:.spec.kind,OBJECT:.spec.name,ERROR:.spec.error[0].text'
  ```

  With an LLM, the explanation is in `spec.details`:

  ```bash
  kubectl --context kind-demo-cluster -n k8sgpt-system get results \
    -o jsonpath='{range .items[*]}{.metadata.name}{": "}{.spec.details}{"\n"}{end}'
  ```

Undo it:

```bash
./scenarios/oomkill.sh --revert
```

It clears the setting and deletes the crash-looping pod, so the Deployment
replaces it right away instead of waiting out the restart back-off.

### 2. Slow memory leak (catalog service)

```bash
./scenarios/slow-leak.sh
```

It sets `demo_settings.catalog_leak_enabled`: both catalog pods start
leaking about 20 MiB a minute against their 128Mi limit, so they are
OOMKilled about 6 minutes later (`--oom-seconds N` changes that). Until then
nothing fails: the catalog answers, every pod is Ready. The script prints the
catalog pods' memory as a share of their limit every 10 seconds, with the
memory alerts as they fire, and stops when `SportsStoreMemoryNearLimit`
fires, saying how long until the OOMKill.

| Time after the script starts | Memory (share of the limit) | What fires |
|---|---|---|
| +1 min | ~20% | nothing |
| ~+3.5 min | ~55% | `SportsStoreMemoryGrowing` (on track to hit the limit within 10 minutes); with Slack, one post per catalog pod |
| ~+5 min | ~80% | `SportsStoreMemoryNearLimit` (Prometheus only) |
| ~+6 min | OOMKilled | `SportsStoreContainerOOMKilled`; with Slack, posted right away |
| ~+12 min | OOMKilled again, CrashLoopBackOff | K8sGPT reports the catalog pod |

- **Dashboard:** *Memory per pod* shows both catalog pods climbing in a
  straight line toward the 100% line, minutes before anything fails.
- **K8sGPT:** silent while the memory climbs, because nothing has failed yet.
  This is the point of the scenario: a leak shows on the dashboard and in a
  trend alert long before any analyzer has a failure to report. The
  restarted catalog leaks again over the same 6 minutes, so K8sGPT, which
  needs the pod in CrashLoopBackOff, reports it only after the second
  OOMKill, about 12 minutes in. Each cycle fires `SportsStoreMemoryGrowing`
  (and posts it) again.
- **The store:** each restart takes the catalog down for a few seconds; when
  both pods are down at once the home page fails (500). Checkout doesn't use
  the catalog and keeps working.

The setting stays on, so after each OOMKill the catalog leaks again. Undo it
(this also restarts the catalog, so its memory is back at baseline):

```bash
./scenarios/slow-leak.sh --revert
```

### 3. Bad config push (ConfigMap change)

```bash
./scenarios/bad-config.sh
```

The web app reads `CATALOG_URL` and `CATALOG_TIMEOUT` (how long a home page
waits for the catalog) from the `sports-store-config` ConfigMap, mounted as
files it re-reads every 10 seconds. The script changes `CATALOG_TIMEOUT`
from `10s` to `500us` (someone meaning 500ms types the wrong unit), with no
rollout and no restart. The kubelet refreshes the mounted files within about
a minute; from then on every home page whose catalog call takes longer than
half a millisecond fails with a 500: on kind, about one in six of the load
generator's home pages (fewer when the cluster is idle). Checkout keeps
working and every pod stays Ready. The script samples the home page before
and after, and waits until every app pod has logged `config reloaded`.

- **The watcher:** the ConfigMap is labelled
  `k8sgpt-detection-pack.io/critical=true`, so the watcher writes a Result
  within seconds of the change: `ConfigMap demo-apps/sports-store-config
  modified: 0 added, 0 removed, 1 changed`. Its `spec.details` lists the
  changed key with digests of the old and new values, never the values. With
  Slack, slack-relay posts it within about 20 seconds:

  ```
  [k8sgpt-detection-pack:cm] ConfigMap demo-apps/sports-store-config
  ConfigMap demo-apps/sports-store-config modified: 0 added, 0 removed, 1 changed
  • CATALOG_TIMEOUT changed
  Result: k8sgpt-system/cm-configmap-sports-store-config-…
  ```

  ```bash
  kubectl --context kind-demo-cluster -n k8sgpt-system get results \
    -l k8sgpt-detection-pack.io/component=cm \
    -o custom-columns='NAME:.metadata.name,OBJECT:.spec.name,ERROR:.spec.error[0].text'
  ```

- **Dashboard:** *App errors* rises to around 10–15% (all routes) about a
  minute after the change, and the Composite Health Score drops by 30;
  nothing restarts, so *Pods & memory* stays flat.
- **K8sGPT:** silent. Every pod is Running and Ready.
- **The app's logs** say why:
  `kubectl --context kind-demo-cluster -n demo-apps logs -l app.kubernetes.io/component=web | grep -E 'config reloaded|Client.Timeout'`

Undo it (puts the original value back the same way, again with about a
minute's delay):

```bash
./scenarios/bad-config.sh --revert
```

What the watcher does not report:

- adding the label to an existing ConfigMap (opting in is not a change);
- removing the label (that is how you opt out);
- ConfigMaps that existed before the watcher started, until they change.

The watcher keeps one Result per ConfigMap and updates it on each change, so
`--revert` updates the same Result. Unlike K8sGPT, the watcher never deletes
its Results; `soft-reset.sh` does.

The watcher's chart has a helm test that runs the same check from a pod:

```bash
helm --kube-context kind-demo-cluster -n k8sgpt-system test k8s-watcher --logs
```

`--logs` needs Helm 4; with Helm 3 it fails on the chart's non-Pod test
resources, so leave it out.

It works in the namespace `k8s-watcher-test` and removes everything
it created when it passes. A failed check prints that namespace's events to
its log, and its pod stays until the next run, so
`kubectl --context kind-demo-cluster -n k8sgpt-system logs k8s-watcher-test-cm`
still shows them. Helm may remove the namespace itself.

### 4. Cache outage

```bash
./scenarios/cache-outage.sh
```

It makes every Postgres catalog read wait 300 ms (`demo_settings.catalog_read_delay_ms`,
`--delay-ms N` changes it) and scales Valkey to 0 replicas. The catalog
service keeps working without its cache, but every home page now pays the
full Postgres read. The script measures home page times at each step: a few
milliseconds at first, still a few with the delay on while the cache hides
it, and several hundred once Valkey is gone. No request fails.

- **Dashboard:** in *Catalog & cache*, the hit ratio drops to 0%, cache reads
  show as `error`, Postgres catalog reads jump, and app latency follows.
  *Cache (Valkey) ready* goes to 0.
- **K8sGPT and the alerts:** silent. A Deployment scaled to 0 has no pod to
  analyze, and nothing fails.

```bash
./scenarios/cache-outage.sh --revert
```

### 5. Database password rotation

```bash
./scenarios/bad-db-secret.sh --reconnect
```

It changes the password in the `sports-store-db-app` Secret. CloudNativePG
pushes the new password into Postgres within seconds, but the app read the
old one into its environment when it started and keeps using it. Nothing
breaks until the app opens new connections; `--reconnect` restarts PgBouncer
so that happens at once. Within about a minute the web app pods and the
catalog pods (which use the same password) fail to log in, their readiness
checks fail, and they leave their Services: the store is down.

- **Dashboard:** *App pods ready* and *Catalog pods ready* drop to 0, and
  *App errors* to 100%.
- **K8sGPT:** about 2 minutes in, one Result per pod (both web app pods and
  both catalog pods): `Readiness probe failed: HTTP probe failed with
  statuscode: 503`. With Slack, one post per pod. The Results don't say why;
  the app's logs do (`SASL authentication failed`).

```bash
./scenarios/bad-db-secret.sh --revert
```

`--revert` restores the original password; CloudNativePG puts it back in
Postgres and the app reconnects without a restart.

## Perses dashboard

`up.sh` port-forwards [Perses](https://perses.dev) in the background. Open
<http://localhost:8080/projects/demo-cluster/dashboards/demo-cluster-overview>
(no login). The port-forward dies with its pod or cluster (a reset, a Docker
restart); bring it back with `./scripts/perses.sh`, stop it with
`./scripts/perses.sh --stop`.

The dashboard, "Summit Sports — Health & Golden Signals", has 36 panels,
refreshes every 5 seconds and shows the last 15 minutes. From top to bottom:

1. **Overview**: a topology panel (what runs where, and where each signal
   comes from); tiles for app pods ready, catalog pods ready, cache (Valkey)
   ready, Postgres instances up, replicas streaming, max replication lag,
   primary changes in the last hour and firing alerts; then the **Composite
   Health Score**, one 0–100 number. It subtracts points for each problem:
   no app pod or fewer than desired, app errors over 1%, p95 latency over
   500 ms, no Postgres primary, an instance down, replication lag over 10 s,
   the app's connection pool saturated, no Valkey pod, and an app or catalog
   container OOMKilled (last 5 minutes) or crash-looping. Its panel
   description lists every term.
2. **App — golden signals**: latency (p50/p95/p99), throughput by status
   class, errors (5xx plus time with no Ready pod), and saturation
   (connection pool and memory).
3. **Pods & memory**: OOMKills (last 15m) and pods crash-looping (app and
   catalog), memory per pod as a share of its limit, and restarts per pod.
4. **Catalog & cache**: cache hit ratio, the catalog's Postgres read delay,
   Postgres catalog reads per second, then the catalog service's latency,
   reads by source (hit, miss, error), errors and saturation.
5. **Postgres — golden signals**: query and wait-for-connection time
   (measured by PgBouncer), throughput, errors (no primary, instances down,
   rollbacks) and saturation (connections and memory).
6. **Details**: instance roles, the primary over time (a failover shows as a
   step), replication lag, PgBouncer connections, the app's connection pool,
   orders and checkout failures, and requests by route.

On a single-node kind cluster the *Firing alerts* tile always shows at least
one: CloudNativePG's `CNPGClusterInstancesOnSameNode`, which is true, since
all three Postgres instances share the one node.

The source is [`perses/demo-cluster-overview.json`](perses/demo-cluster-overview.json),
a Perses `Dashboard` in the project `demo-cluster`, generated by
[`perses/generate.py`](perses/generate.py): edit the script, not the JSON,
and run `python3 perses/generate.py`. Next to it are the
`Project` and the `prometheus` `GlobalDatasource`. `up.sh` loads all three as
the ConfigMap `demo-cluster-perses` (label `perses.dev/resource=true`) in
`monitoring`, and Perses re-reads them every 15 seconds. That also undoes
changes made in the Perses UI: edit the files and re-run `./scripts/up.sh`.

How the dashboard was built, and the PromQL behind it:
[../docs/sre-dashboard-best-practices.md](../docs/sre-dashboard-best-practices.md).

## Slack (optional)

1. Use a Slack workspace and channel you are allowed to post cluster findings
   to. A separate test workspace keeps the demo out of real channels.
2. Create an app at <https://api.slack.com/apps> (**Create New App** > **From
   scratch**), open **Incoming Webhooks**, turn them on, click **Add New
   Webhook to Workspace** and pick the channel. Copy the webhook URL.
3. Put it in `.env` as `SLACK_WEBHOOK_URL`.
4. `./scripts/check-slack.sh` posts a test message; it should print `OK`.
5. `./scripts/up.sh` turns Slack on in the cluster.

With Slack on, `up.sh` also deploys:

- **slack-relay**: the one path to the channel.
  - The K8sGPT operator posts through it. The operator repeats posts for the
    same problem; the relay forwards the first post per object and drops
    repeats until that object has been quiet for 10 minutes, so a fault that
    stays live is posted once.
  - It polls the watcher's Results and posts each new one and each change.
  - Alertmanager sends it `SportsStoreMemoryGrowing` and
    `SportsStoreContainerOOMKilled`
    ([`helm/alertmanager-slack-values.yaml`](helm/alertmanager-slack-values.yaml),
    which `up.sh` adds only with Slack on). Every other alert goes nowhere;
    `SportsStoreMemoryNearLimit` and `SportsStorePodCrashLooping` would post
    again on every cycle of a crash loop.
- **slack-probe**: checks every 30 seconds that the webhook still answers
  (without posting) and exports `slack_webhook_up` to Prometheus.

To turn Slack off, empty `SLACK_WEBHOOK_URL` and re-run `./scripts/up.sh`. It
removes the relay, the probe, their secrets, the K8sGPT Slack sink and the
Alertmanager route.

## LLM (optional)

Set `LLM_API_KEY` (and the model and endpoint, if not OpenAI's) in `.env` and
re-run `./scripts/up.sh`. The options and what the LLM provider receives are
described in the [top-level README](../README.md#llm-optional). Guides:

- Groq free tier: [../docs/groq-free-tier-setup.md](../docs/groq-free-tier-setup.md)
- LM Studio on your laptop: [docs/lm-studio.md](docs/lm-studio.md)

`up.sh` restarts the K8sGPT operator on every run. That matters: after several
failed LLM calls in a row (a bad key, a retired model) the operator stops
asking for explanations until it restarts.

K8sGPT itself (the `k8sgpt-sample` pod) reads the key only when it starts.
`up.sh` replaces the pod when the key, the model or the endpoint changes.

### Local LLM with Ollama

A model on your laptop keeps cluster data on your machine and costs nothing
per call, but it is slower than a hosted model and needs memory: plan for a
32 GB laptop with the default model, `gpt-oss:20b`.

```bash
brew install ollama                        # or see https://ollama.com/download
OLLAMA_HOST=0.0.0.0:11434 ollama serve     # keep this running in its own terminal
ollama pull gpt-oss:20b                    # in another terminal; a one-time download
```

`OLLAMA_HOST=0.0.0.0` makes Ollama listen on your network, so the kind node can
reach it through `host.docker.internal` (a k3d node through
`host.k3d.internal`; set `K8SGPT_BASE_URL` to match). Stop it when you are
done, or use a firewall, if you are on a shared network.

Then set `K8SGPT_LOCAL=true` in `.env` and re-run `./scripts/up.sh`. No key is
needed. For another model or port, also set `K8SGPT_MODEL` and
`K8SGPT_BASE_URL`.

On Linux without Docker Desktop, `host.docker.internal` may not resolve. Use
the Docker bridge address instead:
`K8SGPT_BASE_URL=http://172.17.0.1:11434/v1`.

## Reset and teardown

| Command | What it does |
|---|---|
| `./scripts/soft-reset.sh` | Keeps the cluster. Reverts every active failure scenario, replaces the web app and catalog pods, restarts Prometheus (wipes its data, so graphs start flat), restarts slack-relay (if Slack is on) and the watcher, then deletes all Results and leftover helm-test pods. |
| `./scripts/reset.sh` | `down.sh`, then `up.sh`. Slower, but starts from scratch. |
| `./scripts/down.sh` | Stops the Perses port-forward, then deletes the cluster. |

`down.sh` deletes the cluster through `kind delete cluster --name
$CLUSTER_NAME` (or `k3d cluster delete $CLUSTER_NAME`), so it cannot touch
another cluster. It does delete a cluster of that name you created yourself.
The tool also removes the cluster's context; switch back to your usual one
afterwards.

## Scripts

The setup scripts are in [`scripts/`](scripts), the failure scenarios in
[`scenarios/`](scenarios) (see [Failure scenarios](#failure-scenarios)).
All of them work from any directory.

| Script | What it does |
|---|---|
| `up.sh` | Creates or updates the whole demo. Idempotent. A re-run restarts the app's pods, which also replaces any pod a failure scenario left crash-looping. |
| `down.sh` | Stops the Perses port-forward, deletes the cluster. |
| `reset.sh` | `down.sh` + `up.sh`. |
| `soft-reset.sh` | Returns the cluster to its just-installed state (see above). |
| `perses.sh [--stop]` | Starts or stops the Perses port-forward. Refuses a port that is already in use. |
| `check-pods.sh <namespace> [selector] [wait-seconds]` | Fails if pods are stuck in ImagePullBackOff, CrashLoopBackOff or Pending. |
| `check-slack.sh` | Posts a test message to `SLACK_WEBHOOK_URL`. |
| `lib.sh`, `k8sgpt-lib.sh` | Helpers the other scripts source. `scenarios/lib.sh` builds on `lib.sh` for the failure scenarios. |

The Perses port-forward runs in the background. Its PID file and log are in
`.run/<cluster>/` (gitignored). A script stops a process only if it is still
the one it started.

## Pinned versions

| Component | Version |
|---|---|
| kind node image | `kindest/node:v1.37.0`, pinned by digest in `up.sh` (needs kind v0.33.0+) |
| metrics-server | v0.9.0 |
| kube-prometheus-stack chart | 91.9.0 (`oci://ghcr.io/prometheus-community/charts`, needs Helm 3.8+) |
| perses chart | 0.24.0, Perses v0.55.0 (`https://perses.github.io/helm-charts`) |
| k8sgpt-operator chart | 0.2.29 (`https://charts.k8sgpt.ai`) |
| K8sGPT | `ghcr.io/k8sgpt-ai/k8sgpt:v0.4.39` |
| CloudNativePG operator chart | 0.29.2, operator 1.30 (`https://cloudnative-pg.github.io/charts`) |
| sports-store chart | 0.5.0 ([`apps/sports-store/chart`](apps/sports-store/chart)), with the CloudNativePG `cluster` chart 0.9.0 (Postgres `ghcr.io/cloudnative-pg/postgresql:17`) and the `valkey` chart 1.0.0 (Valkey 9.1, `redis_exporter` v1.88.0), pinned in its `Chart.lock` |
| sports-store image | built from `golang:1.25-alpine`, runs on `gcr.io/distroless/static-debian12:nonroot` |
| sports-store load generator | `curlimages/curl:8.11.1` |
| slack-relay, slack-probe | `python:3.14.8-alpine3.24`; slack-probe adds `prometheus_client` 0.26.0 |
| watcher image | built from `golang:1.27.1`, runs on `gcr.io/distroless/static-debian13:nonroot` (both pinned by digest) |
| watcher helm test | `docker.io/alpine/kubectl:1.37.1` (pinned by digest) |

The chart and image versions are set at the top of
[`scripts/up.sh`](scripts/up.sh), in the manifests and in the sports-store
chart.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `up.sh` stops with `FAIL` | A step failed | Read the log it names (`.run/<cluster>/up-<timestamp>/`), fix the cause, re-run `./scripts/up.sh`. |
| `soft-reset.sh` ends with `done with errors` | One or more steps failed | It lists each failed step with its log (`.run/<cluster>/soft-reset-<timestamp>/`) and last lines. Fix the cause and re-run it, or use `./scripts/reset.sh`. |
| `missing tools: ...` or `Docker (or Podman) is not running.` | A prerequisite is missing | Install it or start Docker or Podman. |
| `kind create cluster` fails or the node never gets Ready | Too little memory for Docker, or kind is older than v0.33.0 | Give Docker at least 6 GB. Upgrade kind, or run `KIND_NODE_IMAGE= ./scripts/up.sh`. |
| `kind cluster 'demo-cluster' not found` (or `k3d cluster ...`) | The cluster was deleted | `./scripts/up.sh` |
| `context 'kind-demo-cluster' points at ...` or `your kubeconfig has no 'kind-demo-cluster' context` | Your kubeconfig lost or changed the cluster's entry | `kind export kubeconfig --name demo-cluster`, or on k3d `k3d kubeconfig merge demo-cluster --kubeconfig-merge-default` |
| ImagePullBackOff or ErrImageNeverPull on sports-store or k8s-watcher | The image was not loaded into the cluster's node | `./scripts/up.sh` |
| `up.sh` stops at "sports-store app + Postgres" | The Postgres image pull is slow on a first run, or a pod can't start | Read the step's log; `kubectl --context kind-demo-cluster -n demo-apps get pods,cluster`. Re-run `./scripts/up.sh`. |
| A scenario says `already broken` | It is still active from an earlier run | Run it with `--revert`, or `./scripts/soft-reset.sh` to revert all of them. |
| `port 18080 is already in use` from a scenario | Another scenario's port-forward, or something else, listens there | `PF_PORT=18081 ./scenarios/<name>.sh` |
| `port 8080 is already in use` | Something else listens on 8080 | `PERSES_PORT=8081 ./scripts/perses.sh` |
| Perses stopped answering | The port-forward died with its pod, the cluster or Docker | `./scripts/perses.sh` |
| The dashboard is missing or out of date | Perses has not re-read the ConfigMap yet, or rejected a file | Wait 15 seconds and reload. Check `kubectl --context kind-demo-cluster -n monitoring logs perses-0 -c perses`. |
| No Result a few minutes after `oomkill.sh` | K8sGPT has not caught the pod failing yet, or the operator has an error | Check `kubectl --context kind-demo-cluster -n demo-apps get pods` and the operator log: `kubectl --context kind-demo-cluster -n k8sgpt-system logs deploy/k8sgpt-operator-controller-manager` |
| Results have no AI text | No `LLM_API_KEY`, a wrong key or model, or the operator stopped calling the LLM after failures | Check `.env` and re-run `./scripts/up.sh`. The `up.sh` header says whether AI explanations are on. |
| AI text is identical to an earlier answer | K8sGPT cached it | `kubectl --context kind-demo-cluster -n k8sgpt-system patch k8sgpt k8sgpt-sample --type merge -p '{"spec":{"noCache":true}}'`. `up.sh` sets it back. |
| `check-slack.sh` prints `FAIL` | The webhook URL is wrong or was revoked | Create a new webhook and update `.env`. |
| No Slack post, but `check-slack.sh` works | Slack was off when `up.sh` ran, or the relay dropped a repeat | Re-run `./scripts/up.sh` (it also restarts the relay when the webhook changed). Check `kubectl --context kind-demo-cluster -n k8sgpt-system logs deploy/slack-relay`. |

## Layout

```
demo-cluster/
├── .env.example          optional settings (LLM, Slack)
├── kind-config.yaml      the kind cluster: one control-plane node
├── scripts/              setup and teardown, see "Scripts" above
├── scenarios/            the failure scenarios, see "Failure scenarios" above
├── apps/
│   └── sports-store/     the demo store (Go): source, Dockerfile, Helm chart (chart/)
├── manifests/
│   ├── k8sgpt/           the K8sGPT resource (a template up.sh renders)
│   ├── slack-relay/      posts K8sGPT, watcher and Alertmanager findings to Slack
│   └── slack-probe/      checks that the Slack webhook answers
├── helm/                 values for kube-prometheus-stack, Perses, the K8sGPT operator, the watcher, the store
├── perses/               the dashboard (and its generator), its project and datasource
└── docs/                 workshops, running K8sGPT with LM Studio, connecting DataAgent
```
