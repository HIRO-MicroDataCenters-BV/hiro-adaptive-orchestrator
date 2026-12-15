Make a recording from the repo root: `demo/record_demo.sh <scenario>` saves `demo/recordings/<scenario>.cast`, or `<scenario>_fail.cast` when a check fails; `demo/record_demo.sh video <scenario>` films its playback into `demo/recordings/video/<scenario>.mov`.

# What each video shows

Every video has four panes:

| Pane | Shows |
|---|---|
| Top left | The scenario's steps, then PASS or FAIL for each check |
| Top right | The OrchestrationProfile status: each decision, who made it (`BY`: model, rules or fallback), and what happened |
| Bottom left | The app's pods: node, restarts, size |
| Bottom right | The AI Decision Service's answers |

- **Model:** Kev answers both placement and rebalance. The service's rules answer only Move or NoOp, and they step in when Kev is down (`BY fallback`).
- **Apps:** the energy videos use `nginx-deployment-2`, which waits for an energy window. The others use `nginx-deployment-1`, which never waits.
- **Main outcomes:** NoOp in `healthy`, placement in `placement`, Move in `node-failure`, AdjustResources in `oom`, AdjustReplicas in `idle`, Escalate in `escalate`.

### 1. [healthy](video/healthy.mov): nothing wrong, nothing done
- The periodic review asks the AI service about the app.
- Kev answers NoOp.
- **Watch:** Status `PeriodicReview NoOp`, BY `model`.

### 2. [placement](video/placement.mov): Kev picks the node for a new pod
- The app grows by one pod, three times: Packed, Balanced, then Spread.
- Kev scores the nodes, and the scheduler puts the pod on Kev's top node.
- **Watch:** AI pane, one placement answer per strategy; Pods, the new pod lands on that node.

### 3. [energy-hold](video/energy-hold.mov) (energy): window closed, so wait
- The energy window is closed, so the review answers NoOp and names the hold.
- A new pod stays Pending behind the energy gate. Running pods are untouched.
- **Watch:** Status `EnergyThreshold NoOp` "EAO holds until…"; Pods, one Pending pod.

### 4. [retry](video/retry.mov) (energy): window opens, the held pod is retried
- A new pod is held while the window is closed.
- When the window opens, the operator deletes the held pod, so its replacement schedules at once. No AI call is needed.
- **Watch:** Status `RetryPendingSchedule Enacted`; Pods, the Pending pod is replaced and runs.

### 5. [stuck-pod](video/stuck-pod.mov): a pod too big for any node is left alone
- The app asks for 1000 CPUs, so its new pod fits on no node.
- The scheduler turned it away, not the energy gate, so the operator leaves it alone and doesn't delete it in a loop.
- **Watch:** Pods, the pod stays Pending; Status, no retry.

### 6. [node-failure](video/node-failure.mov): pods move off a down node
- The kubelet on the app's node is stopped.
- Every pod moves to a healthy node, one per cycle, even inside the cooldown.
- Kev leaves down-node pods to the rules, so BY is `rules`.
- **Watch:** Status `NodeFailure Move Enacted`; Pods, the pods leave the stopped node.

### 7. [node-failure-hold](video/node-failure-hold.mov) (energy): down node, but the window is closed
- The service says Move, but the operator refuses because the energy gate would hold the new pod.
- The pod stays where it is. A hold doesn't count as a failure.
- When the window opens, the pod moves.
- **Watch:** Status `Move Rejected`, then `Move Enacted`.

### 8. [node-failure-no-target](video/node-failure-no-target.mov): down node, but no node is free
- Every other worker is cordoned, so no node can take the pod.
- The service answers NoOp: "no healthy node can take pod".
- After the uncordon, the pod moves.
- **Watch:** Status `NodeFailure NoOp`, then `Move Enacted`.

### 9. [node-failure-pdb](video/node-failure-pdb.mov): down node, but a PDB blocks the eviction
- A PodDisruptionBudget allows no disruption, so the Move is Deferred and the pod stays.
- Once the PDB is deleted, the pod moves.
- **Watch:** Status `Move Deferred`, then `Move Enacted`.

### 10. [dry-run](video/dry-run.mov): report the move, change nothing
- The profile has dry-run on, and a node goes down.
- The status reports "[dry-run] would move…". Nothing is evicted, and no Move is recorded.
- **Watch:** the report in the scenario pane; Pods, nothing moves.

### 11. [gates](video/gates.mov): NoOp explains what was blocked
- Replicas and resources are marked as managed by someone else, and a PDB allows no disruption.
- The NoOp reason lists each blocked action.
- **Watch:** Status `PeriodicReview NoOp`: "replicas are externally managed", "resources are externally managed", "PDB … does not allow disruptions".

### 12. [escalate](video/escalate.mov): AI service down, so the loop pauses
- The AI service is scaled to 0, so a cycle fails (`AIUnavailable`).
- The second failure escalates, and the loop stays paused until a person clears it.
- Once the service is back and the escalation is cleared, reviews resume with NoOp.
- **Watch:** Status `Failed`, `Escalated`, then `NoOp`.

### 13. [autoscaler-hint](video/autoscaler-hint.mov): an undeclared HPA is flagged
- An HPA the profile doesn't declare could fight the operator, so the status flags it.
- Declaring it clears the flag, undeclaring it flags it again, and deleting it clears the flag.
- It only informs; no decision changes. The VPA part is skipped because this cluster has no VPA.
- **Watch:** the PASS lines and the `UndeclaredAutoscaler` flag.

### 14. [oom](video/oom.mov): out of memory, so Kev asks for more
- Memory inside the pod grows past its 128Mi limit, so the pod is OOM-killed and restarts.
- Kev answers AdjustResources: more memory. Only a model gives this answer; the rules can't.
- **Watch:** Pods, RESTARTS 1, then a new pod with MEMORY 192Mi; Status `AdjustResources Enacted`, BY `model`.

### 15. [idle](video/idle.mov): idle pods, so Kev scales down
- The app grows to 3 pods that do nothing.
- Kev answers NoOp until every pod has 10 minutes of usage, then AdjustReplicas: 2 pods.
- The longest video, because the 10-minute wait is real.
- **Watch:** Status `AdjustReplicas Enacted`, BY `model`; Pods, 3, then 2.

**Not in the videos yet:** scale up (`busy`), Kev stopped by hand (`model-down`), and a new pod while the service is down. Reject, Defer and an Escalate chosen by the AI come only from the mock demo, `demo/demo_rebalance_with_mock_agent.sh`.
