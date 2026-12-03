# SRE Dashboard Best Practices

*How we built the [demo-cluster](../demo-cluster/) dashboard: the metrics it reads, the Perses and Prometheus setup, and the SRE patterns behind it. The dashboard covers one small online store, but the patterns are meant to be reused.*

## TL;DR

The demo runs the sports-store app ("Summit Sports"): a Go web app, a catalog service cached in Valkey, and a three-instance CloudNativePG Postgres cluster behind PgBouncer. A 36-panel [Perses](https://perses.dev) dashboard, "Summit Sports — Health & Golden Signals", shows the **golden signals** (Latency, Throughput, Errors, Saturation) for each of those layers, with one Composite Health Score on top. Each failure scenario in [`demo-cluster/scenarios/`](../demo-cluster/scenarios/) shows up in a specific row.

The key takeaways:

1. **Golden signals per layer beat raw metrics.** One LTES row each for the app, the catalog and Postgres tells you which layer moved.
2. **One composite health score is the headline.** Operators watch one number and drill in when it drops.
3. **Empty panels should look healthy, not broken.** Give stat queries an `or vector(0)` fallback so a healthy cluster shows a green 0 instead of "No data".
4. **The app's own 5xx counter misses the worst outages.** A pod that is down, or alive but not Ready, sends no 5xx. Add scrape availability (`up`) and ready replicas to the error signal.
5. **Show memory as a share of each container's limit, and alert on the trend.** A leak is a straight line toward 100%; `predict_linear` warns minutes before the OOMKill.
6. **Generate the dashboard from code.** Edit [`generate.py`](../demo-cluster/perses/generate.py), not the JSON.

---

## 1. What we're monitoring

### 1.1 The components

Everything runs in the `demo-apps` namespace, installed by the sports-store Helm chart ([`demo-cluster/apps/sports-store/chart/`](../demo-cluster/apps/sports-store/chart/)):

| Component | What it is | Metrics |
|---|---|---|
| `sports-store` | Go web app (chi router), 2 pods, 256Mi limit | `sports_store_*` on `/metrics`: requests, latency histogram, in-flight requests, pgx pool, orders, checkout failures |
| `sports-store-catalog` | Go catalog service (same image, run as `/catalog`), 2 pods, 128Mi limit. Serves `/products` from Valkey, reads Postgres on a miss | `sports_store_catalog_*`: cache lookups by result, Postgres reads and read time, requests, its own pool |
| `sports-store-valkey` | Valkey, 1 pod, catalog cache (5s TTL, no persistence) | `redis_*` from the redis_exporter sidecar |
| `sports-store-db-pooler-rw` | PgBouncer, 2 pods, always routes to the current primary | `cnpg_pgbouncer_*` |
| `sports-store-db-1..3` | Postgres 17 under CloudNativePG: 1 primary, 2 replicas, quorum synchronous replication | `cnpg_*` |
| `sports-store-loadgen` | 6 curl shoppers, about 25 req/s and one order a second | none; it exists so every panel has data |

### 1.2 The metric sources

- **App and catalog (LTE plus pool saturation)**: emitted by the Go code in [`metrics.go`](../demo-cluster/apps/sports-store/metrics.go) and [`cmd/catalog/metrics.go`](../demo-cluster/apps/sports-store/cmd/catalog/metrics.go), scraped through two `ServiceMonitor`s in the chart.
- **Postgres and PgBouncer**: CloudNativePG's built-in exporters on the `metrics` port of each instance and pooler pod. The CloudNativePG `cluster` chart creates a `PodMonitor` for each (`monitoring.podMonitor.enabled` in [`values.yaml`](../demo-cluster/apps/sports-store/chart/values.yaml)) and a `PrometheusRule` with CloudNativePG's standard alerts.
- **Valkey**: `redis_exporter`, scraped by the Valkey chart's `ServiceMonitor` (`valkey.metrics.serviceMonitor`).
- **Kubernetes state and resources**: `kube-state-metrics` (ready replicas, restarts, last termination reason, waiting reason, memory limits, PVCs) and cAdvisor (`container_memory_working_set_bytes`), both from kube-prometheus-stack's defaults.
- **Alerts**: the `ALERTS` series Prometheus writes for every pending or firing rule, used by the *Firing alerts* tile.

The memory leak code in [`internal/leak/leak.go`](../demo-cluster/apps/sports-store/internal/leak/leak.go) also exports `sports_store_oomkill_{active,held_bytes,limit_bytes}` and `sports_store_catalog_leak_{active,held_bytes,limit_bytes}`. The dashboard doesn't use them: it shows a leak through cAdvisor and kube-state-metrics, the way you would see a real one. Only `scenarios/slow-leak.sh` reads `sports_store_catalog_leak_active`, to tell when the pods have picked up the setting.

### 1.3 The LTES signal map

Each layer gets a row of four panels, always in the order L, T, E, S:

| Letter | App | Catalog & cache | Postgres |
|---|---|---|---|
| **L**atency | p50/p95/p99 from `sports_store_http_request_duration_seconds` | `/products` p50/p95, Postgres read p95 | PgBouncer query time and wait-for-connection time |
| **T**hroughput | req/s by status class | reads by source (hit, miss, error), Postgres reads | queries via the pooler, commits on the primary |
| **E**rrors | 5xx share plus time unavailable; 4xx separately | `/products` 5xx, share of reads with Valkey unreachable | no primary, instances down, rollback share |
| **S**aturation | pgx pool use, memory % of limit | catalog DB connections % of cap, Valkey memory % of `maxmemory` | connections % of `max_connections`, memory % of limit |

Every saturation panel draws a red dashed line at 100%.

**Best-practice note**: the golden signals come from the Google SRE book. RED (Rate, Errors, Duration) is the same minus saturation; USE (Utilization, Saturation, Errors) is for infrastructure. We use LTES on every layer because the store fails in all of those ways: a leak is a saturation problem, a bad config push an error problem, a cache outage a latency problem.

### 1.4 The Composite Health Score

One 0-100 number. Each term subtracts points on its own, so problems stack. The terms, from the panel description in `generate.py`:

```
100 (baseline)
−50 · no app pod available
−20 · fewer app pods available than desired
−30 · app 5xx or unavailability > 1% (1m)
−20 · app p95 latency > 500 ms
−40 · no Postgres primary (writes impossible)
−20 · a Postgres instance is down
−20 · replication lag > 10 s
−20 · app DB pool > 80% used, or clients waiting in PgBouncer
−10 · no Valkey pod ready (catalog reads all go to Postgres)
−20 · an app or catalog container was OOMKilled (5m) or is in CrashLoopBackOff
```

The query wraps the sum in `clamp_min(..., 0)`. Colours: 80 and above green, 50-79 yellow, below 50 red.

A few terms show what "is anything wrong?" means for a database-backed app:

- **A Postgres instance is down** compares `cnpg_collector_up` with the number of instance PVCs, `count(kube_persistentvolumeclaim_info{namespace="demo-apps", persistentvolumeclaim=~"sports-store-db-[0-9]+"})`, falling back to 3. A pod that is gone stops reporting, so the count of what should exist has to come from somewhere else.
- **Pool saturation and PgBouncer waiting clients** are one term (`clamp_max(... + ..., 1)`), so the same problem seen from both sides costs 20, not 40.
- **A cache outage costs only 10.** The catalog keeps working without Valkey; the latency term catches it if it gets slow enough to matter.

**Best-practice note**: a composite score works only if the penalties match your SLOs. A 1% error rate is fine for one service and an incident for another. Build the score, then tune it against your own history.

---

## 2. Perses + Prometheus setup

### 2.1 The stack

We use **kube-prometheus-stack** (the Prometheus Operator chart): Prometheus, Alertmanager (which routes two of the app's alerts to Slack when `SLACK_WEBHOOK_URL` is set, §4.6), kube-state-metrics, node-exporter, and the Prometheus Operator, which turns `ServiceMonitor`, `PodMonitor` and `PrometheusRule` resources into Prometheus config.

The chart's bundled dashboard UI is off (`grafana.enabled: false`). Dashboards run in [Perses](https://perses.dev), a CNCF dashboard tool whose dashboards are plain resources (`Project`, `GlobalDatasource`, `Dashboard`), installed from its own chart with [`perses-values.yaml`](../demo-cluster/helm/perses-values.yaml).

Installed with Helm, pinned to one chart version (`demo-cluster/scripts/up.sh` runs this):

```bash
helm --kube-context kind-demo-cluster upgrade --install prometheus-stack \
  oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack \
  --version 91.9.0 \
  -n monitoring --create-namespace \
  -f demo-cluster/helm/prometheus-stack-values.yaml
```

### 2.2 Scrape interval tuning

kube-prometheus-stack scrapes every **30 seconds** by default. The demo uses **5 seconds**, set as `prometheus.prometheusSpec.scrapeInterval` (and `evaluationInterval`, with `retention: 6h`) in [`prometheus-stack-values.yaml`](../demo-cluster/helm/prometheus-stack-values.yaml). The app, catalog and Valkey monitors also set `interval: 5s`; the CloudNativePG PodMonitors set none and use the global 5s.

Set the same value as `scrapeInterval` on the Perses datasource ([`perses/datasource.yaml`](../demo-cluster/perses/datasource.yaml)). Perses never queries with a smaller step than that, and without it assumes 1m, so a 2-minute window gets three points and a stat tile can show a value a minute old.

**Why 5s for demos**: with the dashboard's 5s refresh, a fault is on screen within seconds, and a fast OOMKill (about 30 seconds from start to kill) shows as a climb instead of two dots.

**Why not in production**: 6x the samples of 30s scraping, roughly twice the CPU on Prometheus, more disk, more load on kube-state-metrics. Use 15-30s and keep 5s for short debugging sessions.

### 2.3 ServiceMonitor and PodMonitor pattern

The app's ServiceMonitor, from [`templates/monitoring.yaml`](../demo-cluster/apps/sports-store/chart/templates/monitoring.yaml), as `helm template` renders it (labels trimmed):

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: sports-store
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: sports-store
      app.kubernetes.io/instance: sports-store
      app.kubernetes.io/component: web
  endpoints:
    - port: http
      path: /metrics
      interval: 5s
      scrapeTimeout: 4s
```

The catalog's ServiceMonitor in [`templates/catalog.yaml`](../demo-cluster/apps/sports-store/chart/templates/catalog.yaml) is the same with `component: catalog`. The two Services share the `name` and `instance` labels, so `component` is what keeps them apart. Prometheus names each job after its Service, so the queries filter on `job="sports-store"` and `job="sports-store-catalog"`.

Postgres and PgBouncer are scraped by **PodMonitors**, not ServiceMonitors: each Postgres instance has to be scraped on its own (a Service would load-balance across primary and replicas), and the pooler exporter runs in each PgBouncer pod. The CloudNativePG chart creates `sports-store-db-cluster-podmonitor` (selects `cnpg.io/podRole: instance`) and `sports-store-db-pooler-rw-podmonitor` (selects `cnpg.io/podRole: pooler`). Their series carry the pod name, so the Postgres queries filter on `pod=~"sports-store-db-[0-9]+"` and `pod=~"sports-store-db-pooler-.*"`.

**Best-practice note: which monitors Prometheus picks up.** By default kube-prometheus-stack's Prometheus selects only monitors and rules labelled `release: <helm release name>`. The sports-store, CloudNativePG and Valkey charts don't add that label, so the demo turns the default off with `serviceMonitorSelectorNilUsesHelmValues`, `podMonitorSelectorNilUsesHelmValues`, `ruleSelectorNilUsesHelmValues` and `probeSelectorNilUsesHelmValues` all set to `false` under `prometheus.prometheusSpec`. Prometheus then selects every monitor and rule in the cluster. That suits a single-tenant demo cluster. In a shared cluster keep the selector and add the label to your monitors (most charts have an `additionalLabels` value for it).

**Diagnostic** when metrics don't appear:

```bash
kubectl --context kind-demo-cluster -n monitoring \
  port-forward svc/prometheus-stack-kube-prom-prometheus 9090 &
sleep 2
curl -sS http://localhost:9090/api/v1/targets | \
  jq -r '.data.activeTargets[] | "\(.labels.job): \(.health)"'
kill %1   # stop the port-forward
```

If your target isn't listed, the monitor wasn't selected or matched nothing. Check that Prometheus's monitor and namespace selectors allow it, that the Service's (or pod's) labels match the monitor's `selector.matchLabels`, and that the port is **named** (`name: http`) and the monitor's `port` uses that name.

### 2.4 App-side instrumentation

From [`metrics.go`](../demo-cluster/apps/sports-store/metrics.go) (`prometheus/client_golang`):

```go
httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
    Name: "sports_store_http_requests_total",
    Help: "HTTP requests handled, by method, route pattern and status code.",
}, []string{"method", "route", "status"})

httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
    Name:    "sports_store_http_request_duration_seconds",
    Help:    "HTTP request latency, by method and route pattern.",
    Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
}, []string{"method", "route"})
```

The middleware labels each request with chi's route pattern, read after the handler has run (chi knows the pattern only once routing is done):

```go
route := "unmatched"
if rc := chi.RouteContext(r.Context()); rc != nil && rc.RoutePattern() != "" {
    route = rc.RoutePattern()
}
```

The app also exports its pgx pool through a custom collector (`sports_store_db_pool_acquired_connections`, `_idle_connections`, `_max_connections`, `_empty_acquires_total` and more) and two business counters, `sports_store_orders_total` and `sports_store_checkout_failures_total{reason}`. The catalog service exports `sports_store_catalog_cache_lookups_total{result}` (`hit`, `miss`, `error`, `disabled`), `sports_store_catalog_db_reads_total`, the `sports_store_catalog_db_read_duration_seconds` histogram, `sports_store_catalog_read_delay_seconds`, and its pool as `sports_store_catalog_db_pool_acquired_conns` and `sports_store_catalog_db_pool_max_conns`.

**Best-practice notes on instrumentation**:

- **One prefix per service.** `sports_store_*` for the app, `sports_store_catalog_*` for the catalog. One regex finds everything a service emits.
- **Label the route, never the raw URL.** The route pattern keeps the label bounded; requests that match no route become `unmatched`, so a scanner hitting random paths can't create new series.
- **Keep `status` bounded.** A handful of codes. Never put user IDs, order IDs or other unbounded values in labels.
- **Pick histogram buckets for your latencies.** A cached `/products` answers in about a millisecond, so the buckets start at 1ms. The catalog's Postgres read histogram goes up to 60s because the cache-outage scenario adds artificial delay.
- **Pre-create label values.** Both services call `WithLabelValues` for every `reason` and `result` at startup, so those series exist at 0 before the first failure. Otherwise the first event only creates the series, `rate()` misses it, and the panel says "No data" instead of 0.
- **Export the saturation only the process can see.** Pool size, connections in use and waits for a connection are often what runs out first in a database-backed app.

### 2.5 Dashboard as generated code

The dashboard JSON, [`demo-cluster-overview.json`](../demo-cluster/perses/demo-cluster-overview.json), is generated by [`generate.py`](../demo-cluster/perses/generate.py). Edit the script, then, from `demo-cluster/`:

```bash
python3 perses/generate.py
./scripts/up.sh          # or just its "Perses dashboard" step
```

The script writes queries with placeholders (`__NAMESPACE__`, `__APP__`, `__DB_CLUSTER__`, `__CACHE__`) and fills them from one `VALUES` dict when it writes the file (`demo-apps`, `sports-store`, `sports-store-db`, `sports-store-valkey`). Shared pieces are Python strings: the label selectors (`APP_TRAFFIC`, `DB`, `POOL`, `CAT`, `CACHE`, `SVC`) and expressions such as the app 5xx ratio, the primary detection and the OOMKill count, which appear both in their own panels and in the health score. `stat()` and `ts()` helpers set the Perses plugin options in one place.

Why generate instead of hand-editing 36 panels of JSON: the health score reuses the panels' own expressions, so it can't drift from what they show; changing a selector (say, the namespace) is one line, not a search-and-replace; and a change is a few lines of reviewable Python, with the regenerated JSON diff there to check the result.

### 2.6 Provisioning via ConfigMap

The Perses resources live in [`demo-cluster/perses/`](../demo-cluster/perses/): the dashboard, its `Project` ([`project.yaml`](../demo-cluster/perses/project.yaml)) and the `prometheus` `GlobalDatasource`. `do_dashboard` in [`up.sh`](../demo-cluster/scripts/up.sh) puts every `.yaml` and `.json` file there into one ConfigMap, `demo-cluster-perses` in `monitoring`, labelled `perses.dev/resource=true` (`generate.py` stays out). The Perses chart's sidecar copies ConfigMaps labelled `perses.dev/resource=true` in `monitoring` into Perses's provisioning folder, which Perses re-reads every 15 seconds.

Perses reports a rejected resource only in its log and keeps serving the last good version. So `up.sh` doesn't stop at applying the ConfigMap: it waits until the dashboard's `updatedAt` moves past the time of the apply, and fails if Perses logged a provisioning error.

**Best-practice note: never edit dashboards in the Perses UI.** The next provisioning pass overwrites them. The flow is:

1. Change `generate.py` (to experiment, edit in the UI and copy the query back)
2. Regenerate the JSON and commit both files
3. Re-run `./scripts/up.sh`
4. Perses picks it up within 15 seconds

This is GitOps for dashboards. Make it the convention from the start, before a teammate's UI edit silently disappears.

---

## 3. PromQL patterns

The patterns behind the dashboard, quoted from the generated JSON. Swap the metric names and they work elsewhere.

### 3.1 Rate of a counter, without probes and scrapes

```promql
sum(rate(sports_store_http_requests_total{namespace="demo-apps", job="sports-store", route!~"/metrics|/livez|/healthz"}[1m]))
```

- **`route!~...`**: Prometheus scrapes and kubelet probes are requests too. Leave them out, or an idle store looks busy and probe 200s dilute the error ratio.
- **`[1m]`**: shorter windows react faster but are noisier. With 5s scrapes, 1m is 12 samples per rate.

The throughput panel splits the same rate by status class with `label_replace`:

```promql
sum by (class) (label_replace(rate(sports_store_http_requests_total{namespace="demo-apps", job="sports-store", route!~"/metrics|/livez|/healthz"}[1m]), "class", "${1}xx", "status", "(.).."))
```

### 3.2 Latency percentile from a histogram

```promql
histogram_quantile(0.95, sum by (le) (rate(sports_store_http_request_duration_seconds_bucket{namespace="demo-apps", job="sports-store", route!~"/metrics|/livez|/healthz"}[1m]))) * 1000
```

- **`sum by (le)`** adds up the buckets across pods, methods and routes, keeping only the bucket bounds.
- **`* 1000`** to show milliseconds.
- Quantiles from a histogram are estimates within a bucket. Put bucket bounds near your SLO threshold so the estimate is accurate where it matters.

### 3.3 Errors that include unavailability

The *App errors* panel:

```promql
clamp_max(((sum(rate(sports_store_http_requests_total{namespace="demo-apps", job="sports-store", route!~"/metrics|/livez|/healthz", status=~"5.."}[1m])) / clamp_min(sum(rate(sports_store_http_requests_total{namespace="demo-apps", job="sports-store", route!~"/metrics|/livez|/healthz"}[1m])), 0.001)) or vector(0)) + clamp_max((1 - (avg(avg_over_time(up{namespace="demo-apps", job="sports-store"}[1m])) or vector(0))) + (avg_over_time((sum(kube_deployment_status_replicas_available{namespace="demo-apps", deployment="sports-store"}) == bool 0)[1m:5s]) or vector(0)), 1), 1) * 100
```

Three parts, added and capped at 100%:

- **5xx share**: 5xx rate over total rate. `clamp_min(..., 0.001)` avoids dividing by zero; `or vector(0)` covers no traffic at all.
- **Scrape availability**: `1 - avg(avg_over_time(up[1m]))`, the share of the last minute the app's targets were down. A process that is gone emits no 5xx.
- **No Ready pod**: `avg_over_time((... == bool 0)[1m:5s])`, a subquery giving the share of the last minute with zero available replicas. This catches what `up` misses (§5.2).

**Best-practice note**: pair every service's error rate with an availability term. Application metrics alone hide the outages where the application isn't running or isn't receiving traffic.

### 3.4 Which instance is the primary

CloudNativePG exports `cnpg_pg_replication_in_recovery`, the result of `pg_is_in_recovery()`: 0 on the primary, 1 on a replica. Everything primary-specific on the dashboard builds on:

```promql
(max by (pod) (cnpg_pg_replication_in_recovery{namespace="demo-apps", pod=~"sports-store-db-[0-9]+"}) == 0)
```

- `== 0` (a filter, not `== bool`) keeps only the primary's series.
- `max by (pod)` merges series that differ only in `instance` (§5.4).

Use it with `and on (pod)` to restrict another metric to the primary. *Replicas streaming*:

```promql
max(cnpg_pg_replication_streaming_replicas{namespace="demo-apps", pod=~"sports-store-db-[0-9]+"} and on (pod) (max by (pod) (cnpg_pg_replication_in_recovery{namespace="demo-apps", pod=~"sports-store-db-[0-9]+"}) == 0)) or vector(0)
```

The same join gives commits, rollbacks and connections on the primary only. `count()` of it, compared with `< bool 1`, is the "no primary" term in the health score.

*Primary changes (last 1h)*: a promotion is a drop of `in_recovery` from 1 to 0, which `resets()` counts like a counter reset:

```promql
sum(resets((max by (pod) (cnpg_pg_replication_in_recovery{namespace="demo-apps", pod=~"sports-store-db-[0-9]+"}))[1h:5s])) or vector(0)
```

### 3.5 Database latency from the pooler

Postgres has no per-query latency metric without `pg_stat_statements`. PgBouncer keeps per-database totals of query time and query count. Divide their rates:

```promql
(sum(rate(cnpg_pgbouncer_stats_total_query_time{namespace="demo-apps", pod=~"sports-store-db-pooler-.*", database="app"}[1m])) / clamp_min(sum(rate(cnpg_pgbouncer_stats_total_query_count{namespace="demo-apps", pod=~"sports-store-db-pooler-.*", database="app"}[1m])), 0.001)) / 1000
```

PgBouncer counts microseconds, hence `/ 1000`. The same division with `cnpg_pgbouncer_stats_total_wait_time` gives the time a client waited for a server connection. That line climbs during a failover and when the pool is exhausted, often before queries themselves get slower.

### 3.6 Memory as a share of each container's limit

*Memory per pod — % of limit*:

```promql
max by (pod) (container_memory_working_set_bytes{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+"}) / on (pod) max by (pod) (kube_pod_container_resource_limits{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+", resource="memory"}) * 100
```

- **Working set**, not RSS: it is the measure the kubelet uses for eviction and the closest cAdvisor metric to what the kernel compares with the limit. The alerts in §4.6 use it too.
- **Share of the limit, not bytes.** The app's limit is 256Mi, the catalog's 128Mi. In bytes they'd need different thresholds; as a share, 100% means OOMKill for both, and one dashed line covers every pod.
- **`max by (pod)` on both sides, then `/ on (pod)`**: cAdvisor and kube-state-metrics label the same container differently, so reduce both sides to `pod` before dividing (§5.3).
- The pod regex (`sports-store-`, an optional `catalog-`, then the ReplicaSet hash and pod suffix) leaves out the loadgen pods.

### 3.7 Counting OOMKills

kube-state-metrics has no OOMKill counter. It has a restart counter and the reason the container last terminated. Multiply them (*OOMKills (last 15m)*):

```promql
(round(sum(increase(kube_pod_container_status_restarts_total{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+"}[15m]) * on (namespace, pod, container) group_left () (kube_pod_container_status_last_terminated_reason{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+", reason="OOMKilled"} == 1))) or vector(0))
```

- `last_terminated_reason{reason="OOMKilled"} == 1` exists only for containers whose last exit was an OOMKill; the multiplication keeps the restarts of exactly those.
- `round()` because `increase()` extrapolates and returns fractions.
- It is an approximation: if a container's latest exit had another reason, its earlier OOMKills drop out. Good enough for a tile; the `SportsStoreContainerOOMKilled` alert uses the same logic.

### 3.8 Subtractive composite scoring

Schematic (the real query is in `generate.py` and covers every term in §1.4):

```promql
clamp_min(100
 - 50 * (app_pods_available < bool 1)
 - 20 * (app_pods_available < bool on () app_pods_desired)
 - 30 * (app_error_ratio > bool 0.01)
 ...
, 0)
```

- Each comparison uses `bool`, so it returns 0 or 1 and always exists; multiply by the penalty.
- `or vector(0)` inside each term keeps one missing metric from emptying the whole score.
- `clamp_max(a + b, 1)` merges two conditions into one penalty.
- **Best-practice note**: subtracting is simpler than `min()` across components, and problems compound: a crash loop plus a lagging replica scores lower than either alone.

**`>` vs `> bool`**: `> 0.5` is a **filter** that returns the value if true and nothing otherwise; use it with `and on (...)`. `> bool 0.5` is a **boolean** that always returns 1 or 0; use it for multipliers. Mixing them up gives a conditional series that shows all the time, or a penalty that never applies.

### 3.9 "No data" → "0"

```promql
sum(kube_deployment_status_replicas_available{namespace="demo-apps", deployment="sports-store"}) or vector(0)
```

`or vector(0)` returns 0 when the left side has no series. Without it, *App pods ready* would say "No data" exactly when no pod is available, the moment it matters most. Every stat tile on the dashboard has a fallback.

### 3.10 Patterns we didn't use, but you might

**Gaps during outages**: `... and on () (avg(up{job="sports-store"}) == 1)` drops a series while the target is down; with `connectNulls: false` (set on every time series panel) the chart shows a gap, "we don't know", instead of a flat 0. **Conditional limit lines**: `vector(100) and on () (max(saturation_pct) > 30)` draws the 100% line only when something gets close, so an idle panel auto-scales. The shipped panels use neither: §3.3 already shows outages as errors, and the limit line is a plain `vector(100)`.

---

## 4. Dashboard layout decisions

### 4.1 Top-down narrative

Six collapsible rows:

```
Overview                   topology text, 8 state tiles, Composite Health Score
App — golden signals       L, T, E, S for the web app
Pods & memory              OOMKills, crash loops, memory % of limit, restarts
Catalog & cache            hit ratio, read delay, Postgres reads; then L, T, E, S
Postgres — golden signals  L, T, E, S for the database
Details                    instance roles, primary timeline, lag, PgBouncer, app pool, orders, routes
```

The order follows an investigation: is anything wrong (health score), is the store serving (app), is a pod dying (pods & memory), is it a dependency (catalog, Postgres), and which instance or route (details).

The topology panel at the top names every component, where its metrics come from, and the row where each failure scenario shows up: `oomkill.sh` and `slow-leak.sh` in *Pods & memory*, `cache-outage.sh` in *Catalog & cache*, `bad-config.sh` and `bad-db-secret.sh` in *App — golden signals*.

### 4.2 Panel budget

The Overview row has eight tiles of width 3 (app pods ready, catalog pods ready, cache ready, Postgres instances up, replicas streaming, max replication lag, primary changes in the last hour, firing alerts), each answering one question with a colour, and the full-width health score below them. Golden signal rows are four panels of width 6, always L, T, E, S, so your eye knows where to look in every row. Details sit at the bottom, for drill-down only.

36 panels don't fit on one screen. The rows collapse, and the Overview row alone answers "is anything wrong?". Not everything exported gets a panel: the in-flight gauge, the revenue and cart counters and the leak gauges are scraped but not shown.

### 4.3 The "Pods & memory" row

This row exists because the two memory scenarios fail differently:

- `oomkill.sh` sets `demo_settings.oomkill_pod` to one web pod's name. That pod passes its 256Mi limit about 30 seconds after it starts leaking, is OOMKilled, restarts in place, leaks again, and ends in CrashLoopBackOff. The other pod keeps serving, so *App errors* barely moves. The signals are here: a sawtooth in *Memory per pod*, *OOMKills (last 15m)* and *Pods crash-looping* counting up, restarts per minute.
- `slow-leak.sh` makes both catalog pods leak toward their 128Mi limit over about 6 minutes. Nothing fails until the OOMKill; the only early signal is two straight lines climbing toward 100% in *Memory per pod*.

*Memory per pod* and *Container restarts — per minute* put their legends on the right (table mode, last and max), so you can read which pod is climbing or restarting.

### 4.4 Limit lines and y-axes

Every saturation panel has a `vector(100)` series named `limit`, drawn as a red dashed line with no fill: a `querySettings` entry with fixed red, `lineStyle: dashed` and `areaOpacity: 0`, which `ts(..., limit_index=...)` in `generate.py` adds. Because every saturation metric is a percentage of its own limit, the same line means "out of room" on every panel. Y-axes start at 0 and otherwise auto-scale, which is what you want for absolute values (bytes, counts) too.

### 4.5 Positive empty states and legends

For tiles where 0 is the goal (*OOMKills*, *Pods crash-looping*, *Firing alerts*, *Primary changes*), the default colour is green and the first threshold step is yellow or red. With `or vector(0)`, a healthy cluster shows green zeros instead of "No data".

The *Instance roles* table uses an instant query (`instant: true`) and cell rules that show the value 0 as "★ primary" and 1 as "replica". An instance that is down is missing from the table, as the panel description says.

Every stat tile sets `legendMode: "on"` to print its series name (`ready`, `up`, `lag`, `score`) above the number. Time series panels use a `table` legend at `size: "medium"`. A bottom legend at `"small"` shows only 3 rows and hides the rest behind a scroll, which can hide the very pod that is failing; the per-pod and detail panels put the legend on the right, where it gets the full panel height.

### 4.6 Alerts next to the dashboard

A dashboard needs someone looking at it. The chart's [`templates/alerts.yaml`](../demo-cluster/apps/sports-store/chart/templates/alerts.yaml) adds four rules for the web and catalog containers:

| Alert | Fires when | `for` |
|---|---|---|
| `SportsStoreMemoryGrowing` | the memory trend reaches the limit within 10 minutes, and usage is above 40% of the limit | 1m |
| `SportsStoreMemoryNearLimit` | memory above 80% of the limit | none |
| `SportsStoreContainerOOMKilled` | a restart in the last 10 minutes, and the last termination reason is OOMKilled | none |
| `SportsStorePodCrashLooping` | the container is waiting in CrashLoopBackOff | 1m |

`SportsStoreMemoryGrowing` is the early warning for a slow leak. As `helm template` renders it:

```promql
max by (namespace, pod, container) (predict_linear(container_memory_working_set_bytes{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+"}[3m], 600))
> on (namespace, pod, container) max by (namespace, pod, container) (kube_pod_container_resource_limits{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+", resource="memory"})
and on (namespace, pod, container)
max by (namespace, pod, container) (container_memory_working_set_bytes{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+"}) / on (namespace, pod, container) max by (namespace, pod, container) (kube_pod_container_resource_limits{namespace="demo-apps", container=~"web|catalog", pod=~"sports-store-(catalog-)?[a-z0-9]+-[a-z0-9]+", resource="memory"}) > 0.4
```

- `predict_linear(...[3m], 600)` fits a line through the last 3 minutes and extrapolates 10 minutes ahead.
- The floor (`> 0.4`, `monitoring.alerts.memoryGrowingMinRatio` in the chart values) keeps a freshly started container, whose memory always ramps up at first, from tripping it.
- In the slow-leak scenario it fires at about 55% of the limit, roughly 2.5 minutes before the OOMKill; `SportsStoreMemoryNearLimit` follows at 80%.
- `SportsStoreMemoryNearLimit` has no `for`: cAdvisor reports memory every 10-15 seconds, so a fast leak spends only one or two samples above 80%.

When `SLACK_WEBHOOK_URL` is set, [`alertmanager-slack-values.yaml`](../demo-cluster/helm/alertmanager-slack-values.yaml) routes only `SportsStoreMemoryGrowing` and `SportsStoreContainerOOMKilled` to Slack, grouped per container with a 24h repeat interval. The other two resolve and fire again on every crash-loop cycle and would flood the channel. CloudNativePG's chart ships the Postgres alerts. All of them count in the *Firing alerts* tile, `count(ALERTS{namespace="demo-apps", alertstate="firing"}) or vector(0)`.

---

## 5. Gotchas we hit

### 5.1 Monitors that Prometheus ignores

**Symptom**: the Service exposes `/metrics`, but the target never appears in Prometheus.
**Cause**: by default kube-prometheus-stack's Prometheus selects only monitors labelled `release: prometheus-stack`. Third-party charts (CloudNativePG, Valkey) don't add it.
**Fix**: add the label to every monitor, or set the `*SelectorNilUsesHelmValues: false` values (§2.3), as the demo does.

### 5.2 Alive is not the same as serving

**Symptom**: the store is down, but `up == 1` and the 5xx rate is 0.
**Cause**: in the `bad-db-secret.sh` scenario the app process runs but fails its readiness check, so the Service has no endpoints. Prometheus still scrapes every pod behind the Service, Ready or not, so `up` stays 1; and no request reaches the app, so nothing counts a 5xx.
**Fix**: include `kube_deployment_status_replicas_available` in the availability term (§3.3) and in the score.

### 5.3 PromQL label-set mismatch on division

**Symptom**: `(metric_a / metric_b) * 100` returns nothing, or fails with "many-to-one matching must be explicit".
**Cause**: the two sides carry different labels. `container_memory_working_set_bytes` (cAdvisor) and `kube_pod_container_resource_limits` (kube-state-metrics) both have `pod`, but their `instance`, `job` and other labels differ.
**Fix**: aggregate both sides to the labels you want, then join on them, as in §3.6: `max by (pod) (a) / on (pod) max by (pod) (b)`.

### 5.4 Series split when a pod gets a new IP

**Symptom**: a join on `pod` fails with duplicate series right after a restart or failover.
**Cause**: the `instance` label is the pod IP, so for a while the old and new series both exist under the same `pod`.
**Fix**: `max by (pod) (...)` before joining, as in the primary detection (§3.4).

### 5.5 Counting events from counters

**Symptom**: a restart or OOMKill count shows 0.83 or 2.4.
**Cause**: `increase()` extrapolates to the edges of the window, so it rarely returns a whole number.
**Fix**: `round()` the result for counts (§3.7), and pick a window that covers the event you want to count (15m for the tile, 5m in the health score, 10m in the alert).

### 5.6 Stat panel shows "No data" or a stale value

**Symptom**: the query returns a value in Prometheus, but the tile says "No data" or lags a minute behind.
**Cause**: the range result ends in nulls, or the Perses datasource has no `scrapeInterval` and queries with a 1m step.
**Fix**: `calculation: "last-number"` on every StatChart (it skips trailing nulls), and `scrapeInterval: 5s` on the datasource (§2.2).

### 5.7 Breaking a pod through the Deployment spec doesn't break it

**Symptom**: you change the Deployment so its pods run out of memory, and the existing pods keep serving; only a new, failing pod appears and the rollout stalls.
**Cause**: the chart's rolling updates use `maxSurge: 1, maxUnavailable: 0`. Kubernetes starts the new pod first and keeps the old ones until it is Ready.
**Fix**: break running pods through runtime data, not the pod spec. The scenarios write to a `demo_settings` row in Postgres, which every pod reads at startup and every 30 seconds. `oomkill.sh` puts one pod's name in `oomkill_pod`; that pod (matched by its hostname) leaks, and because the setting lives in Postgres, the restarted container leaks again. See [`internal/leak/leak.go`](../demo-cluster/apps/sports-store/internal/leak/leak.go).

### 5.8 *Firing alerts* never reaches 0 on kind

**Symptom**: the tile is red on a healthy cluster.
**Cause**: CloudNativePG's `CNPGClusterInstancesOnSameNode` fires, correctly: all three Postgres instances share the single kind node.
**Fix**: nothing to fix in the demo; know the baseline. In production, spread the instances across nodes.

### 5.9 Perses silently keeps the old dashboard

**Symptom**: you regenerated and re-applied the dashboard, and the UI still shows the old one.
**Cause**: Perses rejects an invalid resource with a log line and keeps the last good version.
**Fix**: `kubectl --context kind-demo-cluster -n monitoring logs perses-0 -c perses`. `up.sh` checks this for you (§2.6).

---

## 6. What we'd change for production

| Demo | Production |
|---|---|
| 5s scrape interval | 15-30s (cost) |
| 6h retention | 15d in Prometheus, 1y in Thanos / Mimir / remote-write |
| Local kube-prometheus-stack | Managed Prometheus or self-hosted Mimir |
| Prometheus selects every monitor in the cluster | `release` label selector, or per-team namespace selectors |
| Four app alerts, two routed to Slack | Alerts tied to SLOs and error budgets, routed to an on-call tool |
| All Postgres instances on one node | Spread across nodes and zones |
| Composite Health for human eyes | Plus an alert when the score stays below 70 for 5 minutes |
| One namespace, no tenant labels | `cluster`, `team`, `service` labels on everything |
| Fixed thresholds (1% errors, 500 ms p95, 80% memory) | Per-service thresholds from the SLO |

The generator, the queries and the patterns transfer as they are. The infrastructure around them is what changes.

---

## 7. References & further reading

- Google SRE book, [Chapter 6 — Monitoring Distributed Systems](https://sre.google/sre-book/monitoring-distributed-systems/): the golden signals.
- [Prometheus Best Practices](https://prometheus.io/docs/practices/): metric naming, labels, alerting.
- [PromQL operators reference](https://prometheus.io/docs/prometheus/latest/querying/operators/): `and`, `or`, `on`, `group_left` and `bool`.
- [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack): the Helm chart we use.
- [CloudNativePG monitoring](https://cloudnative-pg.io/documentation/current/monitoring/): the `cnpg_*` metrics, PodMonitors and the PgBouncer exporter.
- [CloudNativePG cluster chart](https://github.com/cloudnative-pg/charts/tree/main/charts/cluster): the chart's monitoring values.
- [Perses docs](https://perses.dev/perses/docs/): dashboard and datasource resources, provisioning, panel plugins.

---

## 8. Source files in this repo

| File | What's in it |
|---|---|
| [`demo-cluster/perses/generate.py`](../demo-cluster/perses/generate.py) | The dashboard generator: every panel, query, threshold and the health score. Edit this. |
| [`demo-cluster/perses/demo-cluster-overview.json`](../demo-cluster/perses/demo-cluster-overview.json) | The generated Perses dashboard, 36 panels. |
| [`demo-cluster/perses/`](../demo-cluster/perses/) | The Perses project and Prometheus datasource next to it. |
| [`demo-cluster/apps/sports-store/metrics.go`](../demo-cluster/apps/sports-store/metrics.go) | Web app metrics: HTTP middleware, pgx pool collector, business counters. |
| [`demo-cluster/apps/sports-store/cmd/catalog/metrics.go`](../demo-cluster/apps/sports-store/cmd/catalog/metrics.go) | Catalog service metrics: cache lookups, Postgres reads, pool. |
| [`demo-cluster/apps/sports-store/internal/leak/leak.go`](../demo-cluster/apps/sports-store/internal/leak/leak.go) | The memory leak behind the OOMKill and slow-leak scenarios. |
| [`demo-cluster/apps/sports-store/chart/templates/monitoring.yaml`](../demo-cluster/apps/sports-store/chart/templates/monitoring.yaml), [`catalog.yaml`](../demo-cluster/apps/sports-store/chart/templates/catalog.yaml) | The app and catalog ServiceMonitors. |
| [`demo-cluster/apps/sports-store/chart/templates/alerts.yaml`](../demo-cluster/apps/sports-store/chart/templates/alerts.yaml) | The four `SportsStore*` alert rules. |
| [`demo-cluster/apps/sports-store/chart/values.yaml`](../demo-cluster/apps/sports-store/chart/values.yaml) | Resource limits, alert thresholds, CloudNativePG PodMonitors, Valkey exporter. |
| [`demo-cluster/helm/prometheus-stack-values.yaml`](../demo-cluster/helm/prometheus-stack-values.yaml) | Prometheus scrape interval, retention, monitor selectors. |
| [`demo-cluster/helm/alertmanager-slack-values.yaml`](../demo-cluster/helm/alertmanager-slack-values.yaml) | Alertmanager routing to Slack. |
| [`demo-cluster/helm/perses-values.yaml`](../demo-cluster/helm/perses-values.yaml) | Perses: provisioning sidecar, no auth, 15s reload. |
| [`demo-cluster/scripts/up.sh`](../demo-cluster/scripts/up.sh) | `do_dashboard`: loads `perses/` into the ConfigMap and waits for Perses to accept it. |
| [`demo-cluster/scenarios/`](../demo-cluster/scenarios/) | The failure scenarios the dashboard is built to show. |

---

*This document changes as the demo does. If you spot a mistake or have a better pattern, open an issue.*
