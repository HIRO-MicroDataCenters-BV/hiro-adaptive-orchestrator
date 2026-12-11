# Add a rule: a gate, a strategy or a trigger

HIRO decides in layers, and each layer is a list of small rules. A new rule is one function plus one line in its list. To add a model instead, see [decision-models.md](decision-models.md).

```mermaid
flowchart LR
    T["Triggers<br/>operator<br/>when to review an app"] --> G["Gates<br/>AI service<br/>what is blocked now"]
    G --> D["A model, or the rules<br/>what to do"]
    D --> C["Check<br/>every gate and limit"]
    S["Strategies<br/>AI service<br/>how placement scores a node"] --> P["A model, or the scorer<br/>which node"]
```

| You want to… | Add a | In |
|---|---|---|
| Block some changes in some situations | [Gate](#gate) | `ai-decision-service/rebalance/gates.go` |
| Place pods by a new goal, such as energy | [Strategy](#strategy) | `ai-decision-service/scorer/scorer.go` |
| Review an app on a new signal, such as node risk | [Trigger](#trigger) | `internal/rebalance/triggers.go` |

A rule that needs a tunable gets a `Default…` const, an env var, a Helm value and a README row, like every other setting.

## Gate

A gate says what is blocked right now. Every rebalance answer, from a model or the rules, is checked against every gate. Kev only asks about changes the gates allow, and the LLM is told what is blocked.

**1. Write it** in its own file in `ai-decision-service/rebalance/`. Example: no replica change while a pod is Pending.

```go
// pendingPodGate blocks a replica change while a pod of the app is Pending, so the count settles first.
func pendingPodGate(in gateInput) []block {
	for _, p := range in.req.RebalanceContext.CurrentPlacements {
		if p.Phase == string(corev1.PodPending) {
			return []block{{action: orchestrationv1alpha1.RebalanceActionAdjustReplicas,
				reason: "pod " + p.PodName + " is still Pending"}}
		}
	}
	return nil
}
```

`gateInput` holds the request, the time, the settings and each node's class. A `block` matches a change when every field it sets agrees:

| Field set | Blocks |
|---|---|
| None, only `reason` | Every change, like the cooldown |
| `action` | That action |
| `addsPods: true` | Any change that starts pods: a Move, a resize, a scale-up |
| `source` / `target` | A Move off / onto that node |

**2. Add it to `allGates`** in `gates.go`. Order matters: the first matching block gives the reason.

**3. Test it** with a case in `TestBlocks` in `gates_test.go`.

## Strategy

A strategy scores each node the pod is allowed on, 0 to 100, higher is better. The scorer uses it, and so does every model's fallback.

**1. Write the score** and add it to `strategies` in `scorer.go`:

```go
string(orchestrationv1alpha1.PlacementStrategyEnergy): func(in strategyInput) float64 {
	return energyScore(in.node, in.util, in.cfg)
},
```

`strategyInput` holds the node, `util` (each resource's share with the pod placed), the app's pods per zone, and the settings.

**2. Add the name** in three places:
- the constant and the `Enum` marker on `Strategy` in `api/v1alpha1/orchestrationprofile_types.go`
- `validStrategies` in `internal/controller/op_constants.go`
- then [regenerate](#regenerate)

**3. A limit of its own**, like Packed's `PackedMaxUtil`, goes in `Allowed` in `scorer.go`.

**4. Kev needs wording for it:** `strategyWording` and `nodeFacts` in `ai-decision-service/model/kev_model.go`. Without that wording Kev is told Balanced. The LLM gets only the name, so it needs no code.

**5. Test it** with a case in `scorer_test.go`.

## Trigger

A trigger decides when the operator reviews an app. The first one that fires wins. A profile switches each one on with a true/false field in `spec.rebalancing.triggerConditions`.

**1. Write the evaluator** in `internal/rebalance/triggers.go`, with the shared signature:

```go
// evaluateNodeRisk fires when a node running one of the app's pods is at risk.
func (e *TriggerEvaluator) evaluateNodeRisk(ctx context.Context, _ *orchestrationv1alpha1.OrchestrationProfile,
	pods []corev1.Pod) (bool, TriggerResult) {
	// Return true with Reason set, and Detail.Node for a node trigger.
}
```

**2. Add it to `triggers`** at its priority. `PeriodicReview` always fires, so it stays last.

**3. Add its switch** in `api/v1alpha1/orchestrationprofile_types.go`:
- a `bool` field in `TriggerConditions`, with a one-line description, which `kubectl explain` shows
- its row in `Enabled()`
- its name: a `TriggerCondition…` constant, added to the type's `Enum` marker, which status and history use
- then [regenerate](#regenerate), and add the field to the samples in `config/samples/`

**4. Test it:** add a case to `testProfileWithConditions` in `triggers_test.go` (the helper panics on a name it doesn't know), then a test of the trigger.

## Regenerate

After an API change, regenerate the CRD, the deepcopy code and `dist/`, as CI's drift check does:

```bash
make manifests generate
export IMG=$(awk '/newName:/{print $2}' config/manager/kustomization.yaml):$(awk '/newTag:/{print $2}' config/manager/kustomization.yaml)
rm -rf dist && kubebuilder edit --plugins=helm/v2-alpha --force
```

A new field or enum value doesn't break existing profiles.
