"""Generates demo-cluster-overview.json, the demo's Perses dashboard for the
sports-store app (apps/sports-store) and its Postgres cluster.

Edit this file, not the JSON, then regenerate and reload it:

    python3 perses/generate.py
    ./scripts/up.sh          # or just its "Perses dashboard" step

The queries are written with placeholders (__NAMESPACE__, __APP__,
__DB_CLUSTER__, __CACHE__); the values below fill them in when the file is
written.
"""
import json
import os
import sys

OUT = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(os.path.abspath(__file__)), "demo-cluster-overview.json")

# Where up.sh installs the app: the sports-store Helm release in demo-apps.
VALUES = {
    "__NAMESPACE__": "demo-apps",
    "__APP__": "sports-store",
    "__DB_CLUSTER__": "sports-store-db",
    "__CACHE__": "sports-store-valkey",
}

NS = 'namespace="__NAMESPACE__"'
APP = f'{NS}, job="__APP__"'
APP_TRAFFIC = f'{APP}, route!~"/metrics|/livez|/healthz"'
DB = f'{NS}, pod=~"__DB_CLUSTER__-[0-9]+"'
POOL = f'{NS}, pod=~"__DB_CLUSTER__-pooler-.*", database="app"'
CAT = f'{NS}, job="__APP__-catalog"'
CAT_TRAFFIC = f'{CAT}, route="/products"'
CACHE = f'{NS}, job=~"__CACHE__.*"'
# The web app's and the catalog service's containers (the two that have
# memory leak failure scenarios). The pod pattern leaves out loadgen pods.
SVC = f'{NS}, container=~"web|catalog", pod=~"__APP__-(catalog-)?[a-z0-9]+-[a-z0-9]+"'
DS = {"kind": "PrometheusDatasource", "name": "prometheus"}

GREEN, YELLOW, RED, BLUE, PURPLE, ORANGE, GREY = "#73bf69", "#fade2a", "#f2495c", "#5794f2", "#b877d9", "#ff9830", "#8e8e8e"

# ---- shared expressions --------------------------------------------------------

app_rps = f'sum(rate(sports_store_http_requests_total{{{APP_TRAFFIC}}}[1m]))'
app_5xx_ratio = (f'((sum(rate(sports_store_http_requests_total{{{APP_TRAFFIC}, status=~"5.."}}[1m])) '
                 f'/ clamp_min({app_rps}, 0.001)) or vector(0))')
# Unavailable = share of the last minute the app's scrape targets were down,
# or no app pod was Ready (e.g. readiness failing on a bad DB password), so the
# Service had nowhere to send traffic. Capped at 100%.
app_unavail = (f'clamp_max((1 - (avg(avg_over_time(up{{{APP}}}[1m])) or vector(0)))'
               f' + (avg_over_time((sum(kube_deployment_status_replicas_available{{{NS}, deployment="__APP__"}}) == bool 0)[1m:5s]) or vector(0)), 1)')
app_p95 = f'histogram_quantile(0.95, sum by (le) (rate(sports_store_http_request_duration_seconds_bucket{{{APP_TRAFFIC}}}[1m])))'
# Which instance is primary: in_recovery == 0. max by(pod) merges series across pod IP changes.
primary_pods = f'(max by (pod) (cnpg_pg_replication_in_recovery{{{DB}}}) == 0)'
db_expected = f'count(kube_persistentvolumeclaim_info{{{NS}, persistentvolumeclaim=~"__DB_CLUSTER__-[0-9]+"}})'
db_up = f'(sum(cnpg_collector_up{{{DB}}}) or vector(0))'
pool_sat = (f'(sum(sports_store_db_pool_acquired_connections{{{APP}}}) '
            f'/ clamp_min(sum(sports_store_db_pool_max_connections{{{APP}}}), 1))')
pgb_waiting = f'(sum(cnpg_pgbouncer_pools_cl_waiting{{{POOL}}}) or vector(0))'
max_lag = f'(max(cnpg_pg_replication_lag{{{DB}}}) or vector(0))'
cache_ready = f'(sum(kube_deployment_status_replicas_available{{{NS}, deployment="__CACHE__"}}) or vector(0))'
# OOMKills (app and catalog) = restarts whose last termination reason is OOMKilled.
def svc_oomkills(window):
    return (f'(round(sum(increase(kube_pod_container_status_restarts_total{{{SVC}}}[{window}])'
            f' * on (namespace, pod, container) group_left () (kube_pod_container_status_last_terminated_reason{{{SVC}, reason="OOMKilled"}} == 1))) or vector(0))')
svc_crashloop = f'(count(kube_pod_container_status_waiting_reason{{{SVC}, reason="CrashLoopBackOff"}} == 1) or vector(0))'
cat_lookups = f'sum(rate(sports_store_catalog_cache_lookups_total{{{CAT}}}[1m]))'
cat_hit_ratio = f'(sum(rate(sports_store_catalog_cache_lookups_total{{{CAT}, result="hit"}}[1m])) / clamp_min({cat_lookups}, 0.001))'


def q(expr, name=None, instant=False):
    spec = {"datasource": DS, "query": expr}
    if name:
        spec["seriesNameFormat"] = name
    if instant:
        spec["instant"] = True
    return {"kind": "TimeSeriesQuery", "spec": {"plugin": {"kind": "PrometheusTimeSeriesQuery", "spec": spec}}}


def panel(name, desc, plugin, queries):
    return {"kind": "Panel", "spec": {"display": {"name": name, "description": desc},
                                      "plugin": plugin, "queries": queries}}


def stat(name, desc, queries, unit="decimal", steps=None, default=RED, decimals=None, legend=True):
    fmt = {"unit": unit}
    if decimals is not None:
        fmt["decimalPlaces"] = decimals
    spec = {"calculation": "last-number", "format": fmt, "colorMode": "background_solid",
            "thresholds": {"defaultColor": default, "steps": steps or []}, "sparkline": {}}
    if legend:
        spec["legendMode"] = "on"
    return panel(name, desc, {"kind": "StatChart", "spec": spec}, queries)


def ts(name, desc, queries, unit="decimal", colors=None, legend_pos="bottom", values=("last-number", "max"),
       limit_index=None, stacked=False, area=0.15, ymax=None):
    settings = []
    for i, c in enumerate(colors or []):
        if c:
            settings.append({"queryIndex": i, "colorMode": "fixed-single", "colorValue": c})
    if limit_index is not None:
        settings.append({"queryIndex": limit_index, "colorMode": "fixed-single", "colorValue": RED,
                         "lineStyle": "dashed", "areaOpacity": 0})
    y = {"format": {"unit": unit}, "min": 0}
    if ymax is not None:
        y["max"] = ymax
    spec = {"legend": {"position": legend_pos, "mode": "table", "size": "medium", "values": list(values)},
            "yAxis": y,
            "visual": {"display": "line", "lineWidth": 2, "areaOpacity": area, "connectNulls": False,
                       **({"stack": "all"} if stacked else {})}}
    if settings:
        spec["querySettings"] = settings
    return panel(name, desc, {"kind": "TimeSeriesChart", "spec": spec}, queries)


P = {}

# ---- overview -------------------------------------------------------------------

P["topology"] = panel("Topology & signals", "What runs in the __NAMESPACE__ namespace and where each signal comes from.", {
    "kind": "Markdown", "spec": {"text": """\
### Summit Sports — `__NAMESPACE__` namespace

| Component | What it is | Redundancy | Metrics |
|---|---|---|---|
| 🛒 `__APP__` | Go web app (chi) | 2 replicas, PDB | `sports_store_*` on `/metrics` (ServiceMonitor): requests, latency histogram, in-flight, DB pool, orders |
| 📦 `__APP__-catalog` | Catalog service: home page products, cache-aside over Postgres | 2 replicas, PDB | `sports_store_catalog_*` (ServiceMonitor): cache hits/misses, Postgres read time, requests |
| ⚡ `__CACHE__` | Valkey, catalog cache (5s TTL, no persistence) | 1 replica; if down the catalog reads Postgres | `redis_*` from redis_exporter (ServiceMonitor) |
| 🔀 `__DB_CLUSTER__-pooler-rw` | PgBouncer, routes to the current primary | 2 replicas | `cnpg_pgbouncer_*` (PodMonitor): query/wait time, waiting clients |
| 🐘 `__DB_CLUSTER__-1..3` | CloudNativePG Postgres 17 | 1 primary + 2 sync-quorum replicas, auto-failover | `cnpg_*` (PodMonitor): up, replication, transactions, backends; CNPG alert rules |
| ⚙️ `__APP__-loadgen` | 6 curl shoppers | — | drives ~25 req/s and ~1 order/s |

**Read top-down:** the **Composite Health Score** says whether anything is wrong; the **golden signal** rows (Latency · Throughput · Errors · Saturation) say which signal for the app and for Postgres; **Details** show which instance. The failure scenarios in `scenarios/` each show up here: `oomkill.sh` and `slow-leak.sh` in **Pods & memory**, `cache-outage.sh` in **Catalog & cache**, `bad-config.sh` and `bad-db-secret.sh` in **App — golden signals** (errors).
"""}}, [])

P["app_ready"] = stat("App pods ready", "Available replicas of the web app Deployment (kube-state-metrics). Red = none, so the store is down.",
                      [q(f'sum(kube_deployment_status_replicas_available{{{NS}, deployment="__APP__"}}) or vector(0)', "ready")],
                      steps=[{"value": 1, "color": YELLOW}, {"value": 2, "color": GREEN}])
P["catalog_ready"] = stat("Catalog pods ready", "Available replicas of the catalog service. Red = none, so the home page fails.",
                          [q(f'sum(kube_deployment_status_replicas_available{{{NS}, deployment="__APP__-catalog"}}) or vector(0)', "ready")],
                          steps=[{"value": 1, "color": YELLOW}, {"value": 2, "color": GREEN}])
P["cache_up"] = stat("Cache (Valkey) ready", "Available Valkey pods. 0 = no cache: the catalog still works but reads Postgres on every request.",
                     [q(cache_ready, "ready")], steps=[{"value": 1, "color": GREEN}])
P["db_up"] = stat("Postgres instances up", "Instances whose exporter reports Postgres up (cnpg_collector_up). 3 = full redundancy; 2 = still writable (sync quorum ANY 1); 1 = writes block until a replica returns.",
                  [q(f'{db_up}', "up")], steps=[{"value": 2, "color": YELLOW}, {"value": 3, "color": GREEN}])
P["replicas_streaming"] = stat("Replicas streaming", "Standbys streaming from the primary (cnpg_pg_replication_streaming_replicas on the primary).",
                               [q(f'max(cnpg_pg_replication_streaming_replicas{{{DB}}} and on (pod) {primary_pods}) or vector(0)', "streaming")],
                               steps=[{"value": 1, "color": YELLOW}, {"value": 2, "color": GREEN}])
P["repl_lag"] = stat("Max replication lag", "Worst replica's replay lag behind the primary (cnpg_pg_replication_lag). Commits wait for one replica (sync quorum), so lag here means the other replica is behind.",
                     [q(max_lag, "lag")], unit="seconds", decimals=1, default=GREEN,
                     steps=[{"value": 1, "color": YELLOW}, {"value": 10, "color": RED}])
P["failovers"] = stat("Primary changes (last 1h)", "Times a replica was promoted to primary in the last hour (failovers and switchovers): counts drops of pg_is_in_recovery from 1 to 0 per instance.",
                      [q(f'sum(resets((max by (pod) (cnpg_pg_replication_in_recovery{{{DB}}}))[1h:5s])) or vector(0)', "promotions")],
                      default=GREEN, steps=[{"value": 1, "color": YELLOW}])
P["alerts"] = stat("Firing alerts", "Prometheus alerts firing for this namespace (CNPG's alert rules plus kube-prometheus-stack's Kubernetes rules). See Prometheus /alerts for which.",
                   [q(f'count(ALERTS{{{NS}, alertstate="firing"}}) or vector(0)', "alerts")],
                   default=GREEN, steps=[{"value": 1, "color": RED}])

P["health_score"] = stat("Composite Health Score (0-100, lower = worse)", """\
One number for "is anything wrong?". Each term is subtracted independently, so problems stack:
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
Colours: ≥ 80 green, 50-79 yellow, < 50 red. When it drops, the golden-signal rows below show which signal moved.""",
    [q(f"""clamp_min(100
 - 50 * ((sum(kube_deployment_status_replicas_available{{{NS}, deployment="__APP__"}}) or vector(0)) < bool 1)
 - 20 * ((sum(kube_deployment_status_replicas_available{{{NS}, deployment="__APP__"}}) or vector(0)) < bool on () (sum(kube_deployment_spec_replicas{{{NS}, deployment="__APP__"}}) or vector(0)))
 - 30 * (({app_5xx_ratio} + {app_unavail}) > bool 0.01)
 - 20 * (({app_p95} or vector(0)) > bool 0.5)
 - 40 * ((count({primary_pods}) or vector(0)) < bool 1)
 - 20 * ({db_up} < bool on () ({db_expected} or vector(3)))
 - 20 * ({max_lag} > bool 10)
 - 20 * clamp_max(((({pool_sat}) or vector(0)) > bool 0.8) + ({pgb_waiting} > bool 0), 1)
 - 10 * ({cache_ready} < bool 1)
 - 20 * clamp_max(({svc_oomkills("5m")} > bool 0) + ({svc_crashloop} > bool 0), 1)
, 0)""", "score")],
    decimals=0, steps=[{"value": 50, "color": YELLOW}, {"value": 80, "color": GREEN}])

# ---- app golden signals -------------------------------------------------------------

P["app_throughput"] = ts("App throughput — req/s (T)", "Requests per second by status class, excluding probes and Prometheus scrapes. 4xx is normal here (missing pages, failed validation); 5xx is not.",
    [q(f'sum by (class) (label_replace(rate(sports_store_http_requests_total{{{APP_TRAFFIC}}}[1m]), "class", "${{1}}xx", "status", "(.).."))', "{{class}}")],
    unit="requests/sec", values=("last-number", "mean"))
P["app_latency"] = ts("App latency — ms (L)", "Request latency percentiles across all routes (excluding probes and scrapes), from the sports_store_http_request_duration_seconds histogram. p50 is green, p95 yellow and p99 red; the Composite Health Score counts p95 above 500 ms as a problem.",
    [q(f'histogram_quantile(0.50, sum by (le) (rate(sports_store_http_request_duration_seconds_bucket{{{APP_TRAFFIC}}}[1m]))) * 1000', "p50"),
     q(f'{app_p95} * 1000', "p95"),
     q(f'histogram_quantile(0.99, sum by (le) (rate(sports_store_http_request_duration_seconds_bucket{{{APP_TRAFFIC}}}[1m]))) * 1000', "p99")],
    unit="milliseconds", colors=[GREEN, YELLOW, RED])
P["app_errors"] = ts("App errors — % (E)", "Server errors: 5xx share of requests, plus the share of the last minute the app was unavailable: scrape targets down, or no app pod Ready so the Service had no endpoints (a pod that is down or out of rotation never counts its own 5xx). Client errors (4xx) shown separately; they are expected.",
    [q(f'clamp_max({app_5xx_ratio} + {app_unavail}, 1) * 100', "5xx + unavailable"),
     q(f'((sum(rate(sports_store_http_requests_total{{{APP_TRAFFIC}, status=~"4.."}}[1m])) / clamp_min({app_rps}, 0.001)) or vector(0)) * 100', "4xx")],
    unit="percent", colors=[RED, GREY])
P["app_saturation"] = ts("App saturation — % (S)", "How full the app's constrained resources are: connections checked out of the app's pgx pool (% of pool size), and each pod's memory working set as % of its limit (worst pod). Red dashed line = 100%.",
    [q(f'{pool_sat} * 100', "db pool"),
     q(f'max(sum by (pod) (container_memory_working_set_bytes{{{NS}, container="web", pod=~"__APP__-[a-z0-9]+-[a-z0-9]+"}}) / on (pod) sum by (pod) (kube_pod_container_resource_limits{{{NS}, container="web", resource="memory"}})) * 100', "memory"),
     q('vector(100)', "limit")],
    unit="percent", colors=[BLUE, PURPLE], limit_index=2, area=0.1)

# ---- postgres golden signals ------------------------------------------------------------

P["db_throughput"] = ts("Postgres throughput — ops/s (T)", "Queries/s the app sends through PgBouncer, and transactions/s committed on the current primary (includes CNPG's own monitoring queries).",
    [q(f'sum(rate(cnpg_pgbouncer_stats_total_query_count{{{POOL}}}[1m])) or vector(0)', "queries via pooler"),
     q(f'sum(rate(cnpg_pg_stat_database_xact_commit{{{DB}, datname="app"}}[1m]) and on (pod) {primary_pods})', "commits on primary")],
    unit="decimal", colors=[BLUE, GREEN], values=("last-number", "mean"))
P["db_latency"] = ts("Postgres latency — ms (L)", "Average time per query on the database server, and average time a client waited in PgBouncer for a server connection, both measured by PgBouncer for the app database. Wait time climbs during a failover and when the pool is exhausted.",
    [q(f'(sum(rate(cnpg_pgbouncer_stats_total_query_time{{{POOL}}}[1m])) / clamp_min(sum(rate(cnpg_pgbouncer_stats_total_query_count{{{POOL}}}[1m])), 0.001)) / 1000', "query"),
     q(f'(sum(rate(cnpg_pgbouncer_stats_total_wait_time{{{POOL}}}[1m])) / clamp_min(sum(rate(cnpg_pgbouncer_stats_total_query_count{{{POOL}}}[1m])), 0.001)) / 1000', "wait for connection")],
    unit="milliseconds", colors=[BLUE, ORANGE])
P["db_errors"] = ts("Postgres errors — % (E)", "No primary = writes impossible (100% while no instance reports pg_is_in_recovery = false). Instances down = share of the cluster's instances not reporting Postgres up. Rollbacks = share of transactions rolled back on the primary.",
    [q(f'(1 - clamp_max(count({primary_pods}) or vector(0), 1)) * 100', "no primary"),
     q(f'clamp_min(1 - {db_up} / on () ({db_expected} or vector(3)), 0) * 100', "instances down"),
     q(f'(sum(rate(cnpg_pg_stat_database_xact_rollback{{{DB}, datname="app"}}[1m]) and on (pod) {primary_pods}) / clamp_min(sum((rate(cnpg_pg_stat_database_xact_commit{{{DB}, datname="app"}}[1m]) + rate(cnpg_pg_stat_database_xact_rollback{{{DB}, datname="app"}}[1m])) and on (pod) {primary_pods}), 0.001) * 100) or vector(0)', "rollbacks")],
    unit="percent", colors=[RED, ORANGE, GREY])
P["db_saturation"] = ts("Postgres saturation — % (S)", "Connections in use on the primary as % of max_connections, and the worst Postgres container's memory working set as % of its limit. Red dashed line = 100%.",
    [q(f'max((sum by (pod) (cnpg_backends_total{{{DB}}}) and on (pod) {primary_pods}) / on (pod) max by (pod) (cnpg_pg_settings_setting{{{DB}, name="max_connections"}})) * 100', "connections"),
     q(f'max(sum by (pod) (container_memory_working_set_bytes{{{DB}, container="postgres"}}) / on (pod) sum by (pod) (kube_pod_container_resource_limits{{{DB}, container="postgres", resource="memory"}})) * 100', "memory"),
     q('vector(100)', "limit")],
    unit="percent", colors=[BLUE, PURPLE], limit_index=2, area=0.1)

# ---- catalog & cache ------------------------------------------------------------------------

P["cat_hit_ratio"] = stat("Cache hit ratio (1m)", "Share of catalog reads served from Valkey. Near 100% when the cache is healthy (about one Postgres read per TTL, since both catalog pods share Valkey); 0% when Valkey is down.",
    [q(f'({cat_hit_ratio} or vector(0)) * 100', "hit ratio")], unit="percent", decimals=0,
    steps=[{"value": 50, "color": YELLOW}, {"value": 90, "color": GREEN}])
P["cat_delay"] = stat("Catalog read delay", "Artificial delay added to every Postgres catalog read (demo_settings.catalog_read_delay_ms), as last seen by the catalog service. Set by scenarios/cache-outage.sh.",
    [q(f'max(sports_store_catalog_read_delay_seconds{{{CAT}}}) * 1000 or vector(0)', "delay")], unit="milliseconds", decimals=0,
    default=GREEN, steps=[{"value": 1, "color": YELLOW}])
P["cat_db_reads"] = stat("Postgres catalog reads/s", "How often the catalog service reads Postgres. With the cache, about one read per TTL (the pods share Valkey); without it, one per request (concurrent misses in a pod share one read).",
    [q(f'sum(rate(sports_store_catalog_db_reads_total{{{CAT}}}[1m])) or vector(0)', "reads/s")], decimals=2,
    default=GREEN, steps=[{"value": 2, "color": YELLOW}])
P["cat_latency"] = ts("Catalog latency — ms (L)", "Catalog service /products latency (p50, p95), and p95 time of its Postgres reads, including any artificial delay. With a warm cache /products is ~1 ms; without it, every request waits for Postgres.",
    [q(f'histogram_quantile(0.50, sum by (le) (rate(sports_store_catalog_http_request_duration_seconds_bucket{{{CAT_TRAFFIC}}}[1m]))) * 1000', "/products p50"),
     q(f'histogram_quantile(0.95, sum by (le) (rate(sports_store_catalog_http_request_duration_seconds_bucket{{{CAT_TRAFFIC}}}[1m]))) * 1000', "/products p95"),
     q(f'histogram_quantile(0.95, sum by (le) (rate(sports_store_catalog_db_read_duration_seconds_bucket{{{CAT}}}[1m]))) * 1000', "Postgres read p95")],
    unit="milliseconds", colors=[GREEN, YELLOW, BLUE])
P["cat_throughput"] = ts("Catalog reads by source — /s (T)", "Catalog reads per second by how they were served: hit (Valkey), miss (Valkey checked, then Postgres), error (Valkey unreachable, Postgres). Plus reads that actually went to Postgres.",
    [q(f'sum by (result) (rate(sports_store_catalog_cache_lookups_total{{{CAT}, result=~"hit|miss|error"}}[1m]))', "{{result}}"),
     q(f'sum(rate(sports_store_catalog_db_reads_total{{{CAT}}}[1m]))', "Postgres reads")],
    unit="decimal", values=("last-number", "mean"))
P["cat_errors"] = ts("Catalog errors — % (E)", "Catalog /products requests that failed (5xx), and the share of catalog reads where Valkey was unreachable (served from Postgres instead: degraded, not failed).",
    [q(f'((sum(rate(sports_store_catalog_http_requests_total{{{CAT_TRAFFIC}, status=~"5.."}}[1m])) / clamp_min(sum(rate(sports_store_catalog_http_requests_total{{{CAT_TRAFFIC}}}[1m])), 0.001)) or vector(0)) * 100', "5xx"),
     q(f'((sum(rate(sports_store_catalog_cache_lookups_total{{{CAT}, result="error"}}[1m])) / clamp_min({cat_lookups}, 0.001)) or vector(0)) * 100', "cache unreachable")],
    unit="percent", colors=[RED, ORANGE])
P["cat_saturation"] = ts("Catalog saturation — % (S)", "Catalog service Postgres connections in use as % of its cap (DB_MAX_CONNS per pod), and Valkey memory used as % of maxmemory. Red dashed line = 100%.",
    [q(f'(sum(sports_store_catalog_db_pool_acquired_conns{{{CAT}}}) / clamp_min(sum(sports_store_catalog_db_pool_max_conns{{{CAT}}}), 1)) * 100', "catalog DB conns"),
     q(f'(sum(redis_memory_used_bytes{{{CACHE}}}) / clamp_min(sum(redis_memory_max_bytes{{{CACHE}}}), 1)) * 100', "Valkey memory"),
     q('vector(100)', "limit")],
    unit="percent", colors=[BLUE, PURPLE], limit_index=2, area=0.1)

# ---- app pods & memory ------------------------------------------------------------------------

P["oomkills"] = stat("OOMKills (last 15m)", "App and catalog container restarts in the last 15 minutes whose last termination reason was OOMKilled (kube-state-metrics): the container went over its memory limit and the kernel killed it.",
    [q(svc_oomkills("15m"), "OOMKills")], decimals=0,
    default=GREEN, steps=[{"value": 1, "color": RED}])
P["crashloop"] = stat("Pods crash-looping", "App and catalog containers waiting in CrashLoopBackOff: they keep failing, so the kubelet waits longer before each restart (up to 5 minutes).",
    [q(svc_crashloop, "pods")], decimals=0,
    default=GREEN, steps=[{"value": 1, "color": RED}])
P["app_memory"] = ts("Memory per pod — % of limit (S)", "Memory working set of each app and catalog container (cAdvisor) as a share of its container memory limit (app 256Mi, catalog 128Mi). The kernel OOMKills a container that goes over 100% (red dashed line); its line then drops and climbs again after the restart. A slow leak shows as a steady climb: SportsStoreMemoryGrowing fires when the trend reaches the limit within 10 minutes, SportsStoreMemoryNearLimit at 80%.",
    [q(f'max by (pod) (container_memory_working_set_bytes{{{SVC}}}) / on (pod) max by (pod) (kube_pod_container_resource_limits{{{SVC}, resource="memory"}}) * 100', "{{pod}}"),
     q('vector(100)', "limit")],
    unit="percent", legend_pos="right", values=("last-number", "max"), limit_index=1, area=0.1)
P["app_restarts"] = ts("Container restarts — per minute", "Restarts of each app and catalog container over the last minute (kube-state-metrics). During a memory leak scenario each pod restarts about once per OOM cycle, then less often as the CrashLoopBackOff back-off grows.",
    [q(f'sum by (pod) (increase(kube_pod_container_status_restarts_total{{{SVC}}}[1m]))', "{{pod}}")],
    unit="decimal", legend_pos="right", values=("last-number", "max"), area=0.1)

# ---- details ------------------------------------------------------------------------------

P["roles"] = panel("Instance roles", "Current role of each Postgres instance, from pg_is_in_recovery. An instance missing from the table is down.",
    {"kind": "Table", "spec": {"density": "compact", "defaultColumnHidden": True, "columnSettings": [
        {"name": "pod", "header": "Instance", "align": "left"},
        {"name": "value", "header": "Role", "align": "left", "cellSettings": [
            {"condition": {"kind": "Value", "spec": {"value": "0"}}, "text": "★ primary", "textColor": GREEN},
            {"condition": {"kind": "Value", "spec": {"value": "1"}}, "text": "replica", "textColor": BLUE}]}]}},
    [q(f'max by (pod) (cnpg_pg_replication_in_recovery{{{DB}}})', instant=True)])
P["primary_timeline"] = ts("Primary instance over time", "1 while an instance is primary. A failover shows as one line dropping and another rising; the gap between them is the time with no primary.",
    [q(f'max by (pod) (1 - cnpg_pg_replication_in_recovery{{{DB}}})', "{{pod}}")],
    unit="decimal", legend_pos="right", values=("last-number",), area=0.3, ymax=1)
P["lag"] = ts("Replication lag per instance — s", "How far each replica's replayed WAL is behind the primary (0 on the primary).",
    [q(f'max by (pod) (cnpg_pg_replication_lag{{{DB}}})', "{{pod}}")],
    unit="seconds", legend_pos="right", values=("last-number", "max"), area=0.05)
P["pooler"] = ts("PgBouncer connections", "Client connections active and waiting for a server connection, and server connections in use / idle, across both pooler pods (app database). Waiting clients mean the pool is exhausted or the primary is unreachable.",
    [q(f'sum(cnpg_pgbouncer_pools_cl_active{{{POOL}}})', "clients active"),
     q(f'sum(cnpg_pgbouncer_pools_cl_waiting{{{POOL}}})', "clients waiting"),
     q(f'sum(cnpg_pgbouncer_pools_sv_active{{{POOL}}})', "servers active"),
     q(f'sum(cnpg_pgbouncer_pools_sv_idle{{{POOL}}})', "servers idle")],
    unit="decimal", colors=[BLUE, RED, GREEN, GREY], legend_pos="right", values=("last-number", "max"), area=0.05)
P["app_pool"] = ts("App DB connection pool", "The app's pgx pool, summed over app pods: connections checked out, idle, and the maximum. Acquires that had to wait for a free connection are a saturation warning.",
    [q(f'sum(sports_store_db_pool_acquired_connections{{{APP}}})', "acquired"),
     q(f'sum(sports_store_db_pool_idle_connections{{{APP}}})', "idle"),
     q(f'sum(sports_store_db_pool_max_connections{{{APP}}})', "max"),
     q(f'sum(rate(sports_store_db_pool_empty_acquires_total{{{APP}}}[1m]))', "waited acquires/s")],
    unit="decimal", colors=[BLUE, GREY, RED, ORANGE], legend_pos="right", values=("last-number", "max"), area=0.05)
P["orders"] = ts("Orders & checkout failures — per minute", "Business signal: orders placed per minute, and checkouts that failed, by reason. out_of_stock and invalid_input are expected; error means the database call failed.",
    [q(f'sum(rate(sports_store_orders_total{{{APP}}}[2m])) * 60', "orders"),
     q(f'sum by (reason) (rate(sports_store_checkout_failures_total{{{APP}}}[2m])) * 60', "failed: {{reason}}")],
    unit="decimal", colors=[GREEN], legend_pos="right", values=("last-number", "max"), area=0.1)
P["routes"] = ts("Requests by route — req/s", "Request rate per route pattern (chi), excluding probes and scrapes. unmatched = requests to pages that don't exist (404).",
    [q(f'sum by (route) (rate(sports_store_http_requests_total{{{APP_TRAFFIC}}}[1m]))', "{{route}}")],
    unit="requests/sec", legend_pos="right", values=("last-number", "mean"), area=0.05)


def item(x, y, w, h, key):
    return {"x": x, "y": y, "width": w, "height": h, "content": {"$ref": f"#/spec/panels/{key}"}}


def grid(title, items):
    return {"kind": "Grid", "spec": {"display": {"title": title, "collapse": {"open": True}}, "items": items}}


layouts = [
    grid("Overview", [item(0, 0, 24, 7, "topology")]
         + [item(3 * i, 7, 3, 4, k) for i, k in enumerate(["app_ready", "catalog_ready", "cache_up", "db_up", "replicas_streaming", "repl_lag", "failovers", "alerts"])]
         + [item(0, 11, 24, 4, "health_score")]),
    grid("App — golden signals", [item(6 * i, 0, 6, 8, k) for i, k in enumerate(["app_latency", "app_throughput", "app_errors", "app_saturation"])]),
    grid("Pods & memory", [item(12 * i, 0, 12, 4, k) for i, k in enumerate(["oomkills", "crashloop"])]
         + [item(0, 4, 12, 8, "app_memory"), item(12, 4, 12, 8, "app_restarts")]),
    grid("Catalog & cache", [item(8 * i, 0, 8, 4, k) for i, k in enumerate(["cat_hit_ratio", "cat_delay", "cat_db_reads"])]
         + [item(6 * i, 4, 6, 8, k) for i, k in enumerate(["cat_latency", "cat_throughput", "cat_errors", "cat_saturation"])]),
    grid("Postgres — golden signals", [item(6 * i, 0, 6, 8, k) for i, k in enumerate(["db_latency", "db_throughput", "db_errors", "db_saturation"])]),
    grid("Details", [item(0, 0, 6, 8, "roles"), item(6, 0, 9, 8, "primary_timeline"), item(15, 0, 9, 8, "lag"),
                     item(0, 8, 12, 8, "pooler"), item(12, 8, 12, 8, "app_pool"),
                     item(0, 16, 12, 8, "orders"), item(12, 16, 12, 8, "routes")]),
]

dash = {"kind": "Dashboard",
        "metadata": {"name": "demo-cluster-overview", "project": "demo-cluster"},
        "spec": {"display": {"name": "Summit Sports — Health & Golden Signals",
                             "description": "Health and golden signals (latency, throughput, errors, saturation) for the sports-store app, its Valkey-cached catalog service and its CloudNativePG Postgres cluster."},
                 "duration": "15m", "refreshInterval": "5s", "variables": [],
                 "panels": P, "layouts": layouts}}

text = json.dumps(dash, indent=2, ensure_ascii=False) + "\n"
for k, v in VALUES.items():
    text = text.replace(k, v)
with open(OUT, "w") as f:
    f.write(text)
print(f"{len(P)} panels written to {OUT}")
