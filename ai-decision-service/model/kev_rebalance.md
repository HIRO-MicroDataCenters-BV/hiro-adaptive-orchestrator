# Kev rebalance adapter

Provider `kev` for rebalance. Kev answers yes/no questions about **each pod of the app, one call per pod**; code counts the votes into one action.

| File | What it holds |
|---|---|
| `kev_rebalance.go` | The adapter: which questions are asked, their wording, and the votes → one answer |
| `kev_rebalance_test.go` | Exact wording, the votes, and every error path, against a fake Kev |
| `experiments/try_pod_review.py` | The wording trial: 20 cases and sweeps against a live Kev. A Python copy of the questions and votes, so change both together |
| `kev_rebalance.md` | This page |

For placement with Kev, see [kev_model.md](kev_model.md). To switch, replace or add a model, see [docs/decision-models.md](../../docs/decision-models.md).

## Wiring

Off by default. To turn Kev on for rebalance, set:

| Setting | Value |
|---|---|
| `AI_DECISION_SERVICE_REBALANCE_MODEL_PROVIDER` | `kev` |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_BASE_URL` | Kev's address, e.g. `http://host.docker.internal:8009` |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_PATH` | `/v1/systemone` |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_NAME` | `kev-latest` |
| `AI_DECISION_SERVICE_REBALANCE_MODEL_TIMEOUT` | `30s`, the default: one deadline for the whole review, all pods |

The app policy is the service's, the same the LLM is given: `AI_DECISION_SERVICE_REBALANCE_GROW_ABOVE` (0.8), `…_SHRINK_BELOW` (0.6) and `…_RESIZE_STEP` (0.5), described in the [service settings](../README.md).

The usage history needs Prometheus on the operator (`PROMETHEUS_URL`). Without it there are no averages or peaks, so Kev is asked only about moves, and the app's size doesn't change.

## How it works

```mermaid
flowchart TD
    A["Request and assessment"] --> D{"A pod on a down node?"}
    D -- yes --> R["The rules move it<br/>decidedBy: rules"]
    D -- no --> G["Which fixes the gates allow:<br/>a sample answer of each kind through Check"]
    G --> P["Per scheduled pod, one Kev call<br/>with only the questions whose fix is allowed"]
    P --> N{"Any pod asked?"}
    N -- no --> R2["The rules answer<br/>decidedBy: rules"]
    N -- yes --> V["Votes, in the order below"]
    V --> C["The first answer that passes Check<br/>decidedBy: model"]
    V -- none --> O["NoOp: Kev review: no change needed"]
```

- A yes counts at p(yes) of 0.7 or more, and a pod votes only on what it was asked.
- Any error (Kev down, a bad reply, a missing answer, the deadline) sends the rules' answer, with `decidedBy: fallback`.

## The questions

Each question carries its own numbers. The state the questions share holds only the pod, the app's replica bounds and the energy verdict.

| Question | Asked when | Kev reads (example) | Yes when |
|---|---|---|---|
| `busy <resource>` | More pods are allowed, and the pod has a recent average | Over the last 10m, this pod averaged 85% of its cpu request. Is this pod's cpu use too high? | It averaged more than 80% |
| `request short <resource>` | A resize is allowed, the pod has a long-term peak, and an answer can size that resource (cpu, memory) | Over the last 24h, this pod's memory use peaked at 60% of its request. In that time it was killed for running out of memory. Is this pod's memory request too small? | It peaked above 80%, or it was killed for running out of memory |
| `can lose one` | One pod fewer is allowed, and the pod has a recent average | With one pod less, this pod would average at most 1% of its cpu request. Can the app give up one pod? | It would stay under 60% of each request |
| `node busy` | A move is allowed, and the operator's CPU or memory trigger fired on this pod's node | Over the last 10m, this pod's node averaged 92% of its cpu. Is this pod's node too busy? | The node is at the trigger's threshold or above |
| `move` | A move is allowed, and the operator sent its improvement threshold | The best other node is sample-worker2; moving this pod there gains 25 points. Should this pod move to the best other node? | The gain reaches the threshold |

## How the votes become one action

The first one that passes the check is sent:

| Order | Votes | Action | Improvement |
|---|---|---|---|
| 1 | More than half the pods asked are `busy` on a resource | AdjustReplicas to the HPA count on that resource: replicas × average ÷ 80%, at least one more, at most max. None while a pod is unscheduled | Share of yes × 100 |
| 2 | More than half say `request short` on a resource | AdjustResources: the first container's request + 50% | Share of yes × 100 |
| 3 | Every pod of the app says `can lose one` | AdjustReplicas: one fewer | 100 |
| 4 | A pod says `node busy`, and its best other node stays under the limit with it | Move that pod | The gain, at least the threshold |
| 5 | Pods say `move` | Move the surest | Code's gain |

**Example,** on Kind on 2026-12-08: an idle app scaled to 3 pods. Once all three had a 10-minute average, each was asked `can lose one` ("would average at most 1% of its cpu request"). Kev said 0.78, 0.79 and 0.82, so the service sent AdjustReplicas to 2, `decidedBy: model`, and the operator scaled it down. Five minutes later the same went from 2 to 1, the minimum.

## Why it is shaped this way

Each choice was measured with the trial:

| Choice | Why |
|---|---|
| Yes/no questions, not one choice | Choice questions had a last-option bias of about 0.3 |
| Each question carries its own number | A number in the shared state leaked into other questions: 0.75 against 0.19 |
| The limit is written in the question | Kev switches sharply at a stated limit: busy at 75% gave 0.32, at 80% 0.93 |
| "more than 80%", not "at least" | Sharper below the line: a 75% peak gave 0.23 against 0.43 |
| No caution sentence | "Only change when it clearly helps" gave a false yes (a node at 88%) and a false no (an out-of-memory kill) |
| "at most 1%" for an idle pod | Kev doubts a flat "0%": 0.64, under the floor |
| Averages, not live use | A short spike mustn't change the app or move a pod |

## Measured

- **Trial,** 2026-12-08: 20 of 20 cases right, and every sweep point on the right side of 0.7. The closest: node busy at 88% gave 0.64, and can lose one at 60% gave 0.49.
- **Kind,** 2026-12-08: an idle 1-pod app gave NoOp; an idle 3-pod app went 3 → 2 → 1.
- **Latency:** about 0.3–0.6 s per pod with Kev warm on a laptop, and 3–6 s per review on Kind.

## Known gaps

1. The yes floor (0.7) and the majority (more than half) are constants.
2. Only the first container is resized.
3. One pod fewer needs every pod to say yes, so a Pending pod (such as one held for energy) or a pod younger than the recent window blocks it.
4. Prometheus averages only cpu today, so `busy memory` is never asked.
5. Close calls sit near the floor, such as node busy at 88%.
6. The trial copies the Go wording by hand.

## Next steps

1. A Go eval command that replays labelled requests through the adapter, replacing the Python copy.
2. Tune the floor, the majority and the policy settings against that eval.
3. Fine-tune Kev on labelled reviews.
