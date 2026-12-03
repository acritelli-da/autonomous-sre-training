<a href="https://data-agent.co">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.svg">
    <img alt="Build your own autonomous SRE in minutes. A hands-on workshop with K8sGPT, Prometheus and Perses on a local kind cluster. Powered by DataAgent." src="docs/assets/hero-light.svg" width="100%">
  </picture>
</a>

# autonomous-sre-training

Code for a hands-on autonomous SRE workshop. One script builds a local
[kind](https://kind.sigs.k8s.io) cluster running a small online store (a Go
web app and catalog service, a Valkey cache, a highly available Postgres
cluster and a load generator), Prometheus and [Perses](https://perses.dev),
the [K8sGPT](https://k8sgpt.ai) operator, and a small watcher that writes
K8sGPT Results. You then break the store on purpose with a failure scenario
(an OOMKill, a slow memory leak, a bad config push, a cache outage, a
database password rotation) and compare what each layer catches: the
golden-signal dashboard and alerts, K8sGPT's analysis (optionally explained
by an LLM and posted to Slack), and the watcher.

The cluster runs on your laptop. An LLM and Slack are optional.

## Prerequisites

| Tool | Minimum | Tested with |
|---|---|---|
| Docker or Podman (Desktop or Engine), running | 6 GB of memory for Docker or Podman virtual machine | Docker Engine 29.8.1 (Docker Desktop) or  Podman Desktop 1.30.5 |
| [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) | v0.33.0 (for the pinned node image) | v0.33.0 |
| [kubectl](https://kubernetes.io/docs/tasks/tools/) | v1.36 (the cluster runs v1.37) | v1.37.1 |
| [Helm](https://helm.sh/docs/intro/install/) | v3.8 (OCI charts); v4 for `helm test --logs` | v4.3.0 |
| curl, bash | bash 3.2 (the macOS default) or later | bash 3.2.57 |

`up.sh` checks for these tools and for a running container environment (Docker or Podman) before it starts.
To run the demo on a [k3d](https://k3d.io) cluster instead of kind, see
[Using k3d instead of kind](demo-cluster/README.md#using-k3d-instead-of-kind).
You don't need Python or Go on your machine: the apps and the watcher are
built and run in Docker. Go is only for working on the watcher (see
[Repo layout](#repo-layout)).

Optional: a Slack incoming webhook ([Slack](#slack-optional)) and an LLM,
either a cloud API key or a model on your laptop ([LLM](#llm-optional)).
Without them K8sGPT still writes Results, with no AI explanation, and
nothing goes to Slack.

- **Laptop:** 16 GB of RAM. The demo uses about 3 GB (its kind node measured 2.6 GB after setup). Running the LLM on
  your laptop instead (Ollama's default model) needs 32 GB.
- **OS:** macOS or Linux. On Windows, use WSL2 and clone the repo inside WSL
  so the scripts keep their LF line endings.
- **Network:** the first run downloads charts, images and Go and Python
  packages (Docker Hub, quay.io, ghcr.io, gcr.io, registry.k8s.io, GitHub,
  proxy.golang.org, PyPI).

## Quickstart

```bash
git clone https://github.com/data-agent-co/autonomous-sre-training.git
cd autonomous-sre-training/demo-cluster

cp .env.example .env    # optional: LLM key, Slack webhook, container platform (see below)
./scripts/up.sh
```

The environment is built using Docker, by default. See the instructions below to use Podman instead.

From the repository root, `make up` does the same (`make help` lists every
target).

The first run takes about 5–10 minutes (image pulls and builds). `up.sh` is
idempotent: run it again after changing `.env`, or when a step failed.

The scripts only ever act on the cluster `demo-cluster`, through the
context `kind-demo-cluster` (`k3d-demo-cluster` on k3d), and check that this
context points at that cluster before they change anything. One side effect
comes from the cluster tool itself: creating the cluster switches your
current kubectl context to that one. The commands below name the context
explicitly anyway.

**Break the store**: OOMKill one of the web app's two pods, again and again:

```bash
./scenarios/oomkill.sh
```

**See what K8sGPT found.** It scans about every 30 seconds; the crash-looping
`sports-store` pod shows up within a few minutes:

```bash
kubectl --context kind-demo-cluster -n k8sgpt-system get results
kubectl --context kind-demo-cluster -n k8sgpt-system get results -o yaml
```

Without an LLM, each Result names the problem (`spec.error`); with one,
`spec.details` also holds the LLM's explanation.

**Open Perses.** `up.sh` port-forwards it in the background:
<http://localhost:8080/projects/demo-cluster/dashboards/demo-cluster-overview>
(no login). If the port-forward stopped, run `./scripts/perses.sh`.

**Undo the failure:**

```bash
./scenarios/oomkill.sh --revert
```

The other failure scenarios, the store itself, the dashboard and every script
are described in [demo-cluster/README.md](demo-cluster/README.md).

## LLM (optional)

K8sGPT works without an LLM: it still finds problems and writes Results, only
without the AI explanation. To add explanations, fill in `demo-cluster/.env`
and re-run `./scripts/up.sh`.

| Option | `.env` settings | Guide |
|---|---|---|
| OpenAI | `LLM_API_KEY=<key>` (model defaults to `gpt-4o-mini`) | [`.env.example`](demo-cluster/.env.example) |
| Groq free tier | `LLM_API_KEY`, `K8SGPT_MODEL=openai/gpt-oss-20b`, `K8SGPT_BASE_URL=https://api.groq.com/openai/v1` | [docs/groq-free-tier-setup.md](docs/groq-free-tier-setup.md) |
| Ollama on your laptop | `K8SGPT_LOCAL=true` (model `gpt-oss:20b`) | [demo-cluster/README.md](demo-cluster/README.md#local-llm-with-ollama) |
| LM Studio on your laptop | `K8SGPT_LOCAL=true`, `K8SGPT_MODEL`, `K8SGPT_BASE_URL` | [demo-cluster/docs/lm-studio.md](demo-cluster/docs/lm-studio.md) |

Any other OpenAI-compatible API works the same way, through `K8SGPT_MODEL`
and `K8SGPT_BASE_URL`; `.env.example` has an example for Claude.

> **What the LLM provider receives.** With an LLM configured, K8sGPT sends what
> it finds in the cluster (resource names, namespaces, events, error messages)
> to the provider to get an explanation. Its anonymize option (on by default)
> masks some object names, but error and event text can still name your
> resources. Use a provider you are allowed to send that data to, or a model
> on your laptop, which keeps the data on your machine.

## Slack (optional)

Without Slack, Results stay in the cluster and you read them with `kubectl`.
To have K8sGPT post each new Result to a channel, create a Slack
[incoming webhook](https://api.slack.com/messaging/webhooks), put its URL in
`demo-cluster/.env` as `SLACK_WEBHOOK_URL`, check it with
`./scripts/check-slack.sh`, and re-run `./scripts/up.sh`. Use a workspace and
channel you are allowed to post cluster findings to. Step-by-step setup:
[demo-cluster/README.md](demo-cluster/README.md#slack-optional).

## Using Podman

The default container engine used by the tutorial for the kind cluster is Docker. Podman is also supported.

Set the `CONTAINER_PLATFORM` variable in `.env` to `podman` to enable Podman support:

```
# ─── Container platform ───────────────────────────────────────────────
# Container CLI the scripts build and load images with: docker (default)
# or podman. 
CONTAINER_PLATFORM=podman
```

## Reset and teardown

Run these from `demo-cluster/`:

| Command | What it does |
|---|---|
| `./scripts/soft-reset.sh` | Keeps the cluster and returns it to its just-installed state: reverts every active failure scenario, replaces the store's app pods, wipes Prometheus data, deletes all Results. |
| `./scripts/reset.sh` | Deletes the cluster and builds it again (`down.sh`, then `up.sh`). |
| `./scripts/down.sh` | Stops the Perses port-forward, then deletes the cluster (kind or k3d). |

From the repository root, `make down` runs `down.sh`.

`down.sh` deletes only the cluster `demo-cluster`, through `kind delete
cluster` (or `k3d cluster delete`). The tool also removes its context, so
switch back to your usual one afterwards (`kubectl config use-context <name>`).

## Next steps: connect the cluster to DataAgent

K8sGPT tells you what broke. To see an autonomous SRE platform detect the same failures, run a root cause analysis and propose a remediation plan, connect this cluster to DataAgent's free trial by [following the steps here.](demo-cluster/docs/connect-dataagent/README.md)

## Repo layout

```
.
├── demo-cluster/         the workshop cluster: start here
│   ├── scripts/          up, down, reset, helpers
│   ├── scenarios/        the failure scenarios (each undone with --revert)
│   ├── apps/sports-store/  the demo store: Go source, Dockerfile, Helm chart
│   ├── manifests/        K8sGPT resource, Slack relay and probe
│   ├── helm/             values for kube-prometheus-stack, Perses, the K8sGPT operator, the watcher and the store
│   ├── perses/           the dashboard (and its generator), its project and datasource
│   ├── docs/             workshops, running K8sGPT with LM Studio, connecting DataAgent
│   └── .env.example      optional settings (LLM, Slack)
├── k8s-watcher/              Go source of the watcher
├── charts/k8s-watcher/       Helm chart for the watcher
└── docs/                 Groq setup, how the dashboard was built
```

The **watcher** is a small Go service that turns Kubernetes Warning events (EV
lane) and changes to opted-in ConfigMaps (CM lane) into K8sGPT Result objects.
The demo runs the CM lane only. [k8s-watcher/README.md](k8s-watcher/README.md)
describes what it reports and how to configure it. To work on it (Go 1.27.1),
from the repository root:

```bash
make test       # go test -race in k8s-watcher/
make image      # docker build -t localhost/k8s-watcher:dev k8s-watcher/
make helm-lint  # lint and render charts/k8s-watcher
make ci         # every CI check; none needs a cluster
```

`up.sh` rebuilds the image and loads it into the cluster on every run.

## Troubleshooting

- **A setup step failed.** `up.sh` prints `FAIL`, the step's log file and its
  last 20 lines, then stops. Every step logs to
  `demo-cluster/.run/demo-cluster/up-<timestamp>/NN-<step>.log`; the K8sGPT
  resource it applied is saved there too, as `k8sgpt-cr.yaml`. Fix the cause
  and re-run `./scripts/up.sh`.
- **The container environment (Docker or Podman) is not running, or runs out of memory.** Start Docker or Podman and give it
  at least 6 GB (Docker or Podman Desktop: Settings > Resources).
- **kind fails to start the node.** The pinned node image needs kind v0.33.0
  or later. Upgrade kind, or run with `KIND_NODE_IMAGE= ./scripts/up.sh` to use
  your kind version's default image.
- **Port 8080 is busy.** `PERSES_PORT=8081 ./scripts/perses.sh`.
- **No AI text in the Results.** Check the key and model in `.env`, then
  re-run `./scripts/up.sh`; it also restarts the operator, which stops
  calling the LLM after repeated failures. See
  [demo-cluster/README.md](demo-cluster/README.md#llm-optional).

More cases: [demo-cluster/README.md](demo-cluster/README.md#troubleshooting).

## About

Maintained by Data Agent Inc. ([data-agent.co](https://data-agent.co)), which
also builds a commercial autonomous observability and remediation platform.
See [MAINTAINERS.md](MAINTAINERS.md).

## Disclaimer

Educational workshop code, provided as-is, without warranty or support. Not
for production use.
K8sGPT is a CNCF project; this project is not affiliated with or endorsed by
K8sGPT or the CNCF.
The Apache License 2.0 does not grant permission to use the trade names,
trademarks or product names of Data Agent Inc.

## License

Apache License 2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE). The watcher
contains code copied from other Apache-2.0 projects; see
[k8s-watcher/NOTICE](k8s-watcher/NOTICE).
