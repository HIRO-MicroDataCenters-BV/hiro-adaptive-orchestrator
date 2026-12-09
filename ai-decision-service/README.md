# AI Decision Service

The decision agent the operator calls, in place of the mock agent. One endpoint serves both flows:

- **Placement** (no `rebalanceContext`): scores every candidate node.
- **Rebalance** (`rebalanceContext` set): picks a rebalance action.

It only decides: it has no Kubernetes client and never calls the cluster. The operator sends all the data it needs.

It is a separate Go module (own `go.mod`), like `scheduler-plugin/`. It imports the request/response contract from the root module's `pkg/placement` (`replace => ../`).

## Current behaviour

| Flow | Answer | `decidedBy` |
|------|--------|-------------|
| Placement | The model scores the candidates when one is set; otherwise the scorer, with the profile's strategy (below) | `model`; `scorer` when the model is off; `fallback` when it fails |
| Rebalance | The model answers when one is set; otherwise the rules: move a pod off a down node to the best healthy node, else `NoOp`, listing what is blocked | `model`; `rules` when the model is off or nothing can change; `fallback` when the model fails or its answer fails the check |

### Placement scorer (`scorer/`)

Utilisation is worked out per resource **after** placing the pod: `(max(requested, used) + pod request) / allocatable`. Used is the node's `usedRecentAverage` when the request has it (rebalance with Prometheus), so a short spike doesn't count, otherwise `usedNow`. It counts when it is above the requests, so a busy node doesn't look empty; when it's unknown, requests alone are used.

| Strategy | Prefers | Score |
|----------|---------|-------|
| `Packed` | Fuller nodes, so others stay empty | `100 × average utilisation`; 0 when any resource is above the packed limit |
| `Balanced` (default) | Emptier nodes, no hotspots | `100 × (1 − highest utilisation)`, minus a penalty when CPU and memory are uneven |
| `Spread` | Fewer of the app's pods per zone, then per node | Weighted mix of the zone part, the node part and the Balanced score |

- **Fits** (`scorer.Fits`, one rule for the scorer, every model and every Move): every resource the pod asks for, a GPU included, must fit in what the node has left. A resource the node doesn't list counts as none. A node it doesn't fit on scores 0.
- **Allowed** (`scorer.Allowed`): utilisation of the scored resources is at most 100%, and under Packed no resource may go above the packed limit. A node that isn't allowed scores 0.
- A node with unknown usage gets the neutral unknown score, and is never dropped.
- The awareness flags pick the resources (CPU, memory). None set means both.
- The reason names the best node, e.g. `Balanced: node-2 best (score 74)`.
- **Smallest unit that fits:** for a resource listed in `AI_DECISION_SERVICE_SCORER_UNIT_SIZE_LABELS`, each score is multiplied by the smallest unit among the nodes it fits on, divided by this node's. See [GPUs and other devices](#gpus-and-other-devices).

### GPUs and other devices

A GPU is just another resource in the pod's requests, so nothing here names it. For a cluster with different GPUs (say an H100, a T4 and CPU-only nodes):

| You want | How |
|---|---|
| A big model only on a big GPU | Required `nodeAffinity` on the GPU memory label; Kubernetes enforces it, and rebalance only moves the pod to nodes that match |
| CPU work kept off GPU nodes | Taint the GPU nodes; GPU pods tolerate the taint |
| A small model on the smallest GPU that fits | Nothing: with [GPU Feature Discovery](https://github.com/NVIDIA/k8s-device-plugin) labels, the default `nvidia.com/gpu=nvidia.com/gpu.memory` does it |
| Another vendor or device | Add its `resource=label` pair to `AI_DECISION_SERVICE_SCORER_UNIT_SIZE_LABELS` |

```yaml
# a pod that needs more than 40 GiB per GPU
resources:
  limits:
    nvidia.com/gpu: 1
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - {key: nvidia.com/gpu.memory, operator: Gt, values: ["40960"]}  # MiB
```

Without a label, a node keeps its whole score. An app that states no GPU need may land on the smallest GPU, so state the need with `nodeAffinity`. GPU usage isn't measured yet.

### Placement model (`model/`)

Off by default (`AI_DECISION_SERVICE_MODEL_PROVIDER` empty). With a provider set:

1. The scorer runs first, so its answer is ready if the model fails.
2. The nodes the pod can't go to (not **Allowed**, above) are hidden from the model and score 0. If no node is left, the scorer answers and the model isn't asked.
3. The model is asked, and given up on after `AI_DECISION_SERVICE_MODEL_TIMEOUT`.
4. **Check**, the same for every model: each candidate needs exactly one score from 0 to 100. A model error, a timeout or a failed check sends the scorer's answer with `decidedBy: fallback`.

The log also records the scorer's answer beside the model's, so the two can be compared.

| Provider | Adapter | Details |
|---|---|---|
| `kev` | `model/kev_model.go` | [model/kev_model.md](model/kev_model.md): wiring, how it works, accuracy, gaps, next steps |
| `openai-compatible` | `model/openai_model.go` | Any OpenAI-style LLM: [settings and example values](../docs/decision-models.md#2-switch-a-model) |

**Using, switching or adding a model** (Kev, an LLM or any other): see [What changes for a new model](../docs/decision-models.md#what-changes-for-a-new-model). Kev and any OpenAI-style LLM need settings only; only a model with its own API needs an adapter.

### Rebalance (`rebalance/`)

It decides from facts in the request (node conditions, history, PDB, EAO), not from the trigger.

1. **Gates** block what isn't safe now:
   - Cooldown blocks every change.
   - Externally managed replicas or resources block that action.
   - A PDB with no disruptions left blocks Move.
   - A fresh EAO `Hold` blocks anything that starts new pods (Move, resize, scale-up), since those pods would sit Pending. Scale-down is still allowed.
   - A recent Move blocks taking a pod off the node it filled (unless that node is now at risk), and blocks moving one back to the node it emptied.
2. **Rule:** a pod on a down node (`Ready` not `True`) moves to the best healthy candidate. Leaving a down node skips the gates; the eviction API still enforces the PDB.
3. **Validate** checks the answer against the request and the gates. A failed check sends `NoOp` with `decidedBy: fallback`.

A node is at risk when it is cordoned or has a risk condition (below); it is never a Move target.

### Rebalance model (`model/`)

Off by default (`AI_DECISION_SERVICE_REBALANCE_MODEL_PROVIDER` empty). It has its own settings, separate from placement's, so each flow can use a different model. With a provider set:

1. The gates and the rules run first (`rebalance.Assess`), so the rules' answer is ready if the model fails.
2. **Nothing can change** (a cooldown, with no pod on a down node): the rules answer, and the model isn't asked.
3. The model is asked, and given up on after `AI_DECISION_SERVICE_REBALANCE_MODEL_TIMEOUT`.
4. **Check**, the same for every model: the gates and validate above, plus the **must-do**: while a pod is on a down node and a healthy node can take it, the answer must move a pod off a down node. A model error, a timeout or a failed check sends the rules' answer with `decidedBy: fallback`.

Two adapters do rebalance with settings only: Kev, which asks yes/no questions per pod and counts the votes ([kev_rebalance.md](model/kev_rebalance.md)), and `openai-compatible` for any OpenAI-style LLM. See [settings and example values](../docs/decision-models.md#2-switch-a-model).

Each answer writes one JSON log line: `requestId`, `flow`, `decidedBy`, `latencyMilliSec`, `inputHash` (same input, same hash), `nodes` and the response.

## Endpoints

| Method | Path | |
|--------|------|-|
| `POST` | `/api/v1/agent/placement/decision` | Placement or rebalance decision |
| `GET` | `/healthz` | Liveness/readiness, returns `OK` |

Bad JSON, an empty body or a body over the size limit returns `400`.

## Configuration

Every setting has a default (`server/config.go`) and an env var:

| Env var | Default | |
|---------|---------|-|
| `AI_DECISION_SERVICE_PORT` | `8080` | Listen port |
| `AI_DECISION_SERVICE_READ_TIMEOUT` | `5s` | Max time to read a request |
| `AI_DECISION_SERVICE_MAX_BODY_BYTES` | `5242880` (5 MiB) | Max request body |
| `AI_DECISION_SERVICE_HEALTH_PATH` | `/healthz` | Health path |
| `AI_DECISION_SERVICE_DECISION_PATH` | `/api/v1/agent/placement/decision` | Decision path |
| `AI_DECISION_SERVICE_SCORER_PACKED_MAX_UTIL` | `0.85` | Packed: a node above this utilisation scores 0 |
| `AI_DECISION_SERVICE_SCORER_IMBALANCE_PENALTY` | `0.2` | Balanced: how much a CPU/memory gap lowers the score |
| `AI_DECISION_SERVICE_SCORER_SPREAD_ZONE_WEIGHT` | `0.6` | Spread: weight of "fewer app pods in the zone" |
| `AI_DECISION_SERVICE_SCORER_SPREAD_NODE_WEIGHT` | `0.3` | Spread: weight of "fewer app pods on the node" |
| `AI_DECISION_SERVICE_SCORER_SPREAD_BALANCED_WEIGHT` | `0.1` | Spread: weight of the Balanced tie-break |
| `AI_DECISION_SERVICE_SCORER_ZONE_LABEL` | `topology.kubernetes.io/zone` | Node label that names its zone |
| `AI_DECISION_SERVICE_SCORER_UNKNOWN_SCORE` | `50` | Score for a node whose usage is unknown |
| `AI_DECISION_SERVICE_SCORER_UNIT_SIZE_LABELS` | `nvidia.com/gpu=nvidia.com/gpu.memory` | `resource=label` pairs, comma-separated: a pod asking for the resource prefers the smallest unit that fits, read from the node label. See [GPUs and other devices](#gpus-and-other-devices) |
| `AI_DECISION_SERVICE_MODEL_PROVIDER` | `""` | Placement model: `""` = off (the scorer answers), `kev` = Kev's System One API, `openai-compatible` = any OpenAI-style LLM. See [docs/decision-models.md](../docs/decision-models.md) |
| `AI_DECISION_SERVICE_MODEL_BASE_URL` | `""` | Model's address; the full URL is base URL + path. Required with a provider |
| `AI_DECISION_SERVICE_MODEL_PATH` | `""` | Model's API path, e.g. `/v1/systemone` for Kev. Required with a provider |
| `AI_DECISION_SERVICE_MODEL_NAME` | `""` | Model name sent with each request, e.g. `kev-latest`. Required with a provider |
| `AI_DECISION_SERVICE_MODEL_API_KEY` | `""` | Key for a hosted model, sent as a bearer token; empty = no key. In the chart it comes from a Secret (`aiDecisionService.modelApiKeySecret`), never from `aiDecisionService.config` |
| `AI_DECISION_SERVICE_MODEL_REASONING_EFFORT` | `""` | `openai-compatible` only: sent as `reasoning_effort` when set, e.g. `none` so a thinking LLM answers in time; empty = not sent |
| `AI_DECISION_SERVICE_MODEL_TIMEOUT` | `5s` | Gives up on the model after this; the scorer answers instead. Keep it under the operator's `DECISION_AGENT_TIMEOUT` (8s) |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_PROVIDER` | `""` | Rebalance model: `""` = off (the rules answer), `kev` = Kev (System One API), `openai-compatible` = any OpenAI-style LLM. See [docs/decision-models.md](../docs/decision-models.md) |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_BASE_URL` | `""` | Rebalance model's address; the full URL is base URL + path. Required with a provider |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_PATH` | `""` | Rebalance model's API path. Required with a provider |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_NAME` | `""` | Rebalance model name sent with each request. Required with a provider |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_API_KEY` | `""` | Key for a hosted rebalance model; empty = no key. In the chart it comes from a Secret (`aiDecisionService.rebalanceModelApiKeySecret`) |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_REASONING_EFFORT` | `""` | The same as placement's, for the rebalance model |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_TIMEOUT` | `30s` | Gives up on the rebalance model after this; the rules answer instead. Keep it under the operator's `REBALANCE_DECISION_TIMEOUT` (60s) |
| `AI_DECISION_SERVICE_REBALANCE_EAO_STALE_AFTER` | `15m` | EAO data older than this is ignored. Keep it above how often the EAO updates (every 10m), or a real Hold is ignored between updates |
| `AI_DECISION_SERVICE_REBALANCE_FLIP_MOVE_ACTION_WINDOW` | `30m` | How long a Move blocks churn and ping-pong moves |
| `AI_DECISION_SERVICE_REBALANCE_RISK_CONDITIONS` | `MemoryPressure,DiskPressure,PIDPressure,NetworkUnavailable` | Node conditions that mark a node at risk when `True` |
| `AI_DECISION_SERVICE_REBALANCE_GROW_ABOVE` | `0.8` | Share of its request a pod may use before the app grows: more pods when its recent average is above it, a bigger request when its long-term peak is |
| `AI_DECISION_SERVICE_REBALANCE_SHRINK_BELOW` | `0.6` | One pod fewer only when every pod would average below this share of each request without it. Must be below `GROW_ABOVE` |
| `AI_DECISION_SERVICE_REBALANCE_RESIZE_STEP` | `0.5` | Share of the current request a resize adds |
| `AI_DECISION_SERVICE_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`; `debug` adds the full request body |

An invalid value stops the service at startup with a clear error.

In the umbrella chart, set them under `aiDecisionService.config`. The port comes from `aiDecisionService.port`.

## Build, test, run

```bash
make test-ai-decision-service           # go test in this module (root `go test ./...` skips it)
make build-ai-decision-service          # bin/ai-decision-service
make docker-build-ai-decision-service   # image, built from the repo root

(cd ai-decision-service && go run ./cmd)   # local, on :8080
curl localhost:8080/healthz
```

## Deploy

- **Kind:** `deploy/scripts/deploy_full_stack_with_helm.sh`. The AI Decision Service is on by default (`USE_AI_DECISION_SERVICE=true`), with no model. To turn one on, pass its settings to the script; see [docs/decision-models.md](../docs/decision-models.md#2-switch-a-model).
- **Helm:** `--set aiDecisionService.enable=true`. The chart points the operator's `DECISION_AGENT_URL` at it. Enable only one of `aiDecisionService` and `mockAgent`.
- **Plain manifest:** `deploy/manifests/ai_decision_service.yaml`.
- **Release:** `release.yml` pushes `ghcr.io/<repo>/ai-decision-service:<version>`. `deploy.yml` turns it on with the `AI_DECISION_SERVICE_ENABLE` repo variable.
