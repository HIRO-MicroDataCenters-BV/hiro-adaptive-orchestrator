# Model experiments

Trials that check a model's wording on hand-made cases before an adapter changes. They call the model directly; nothing here is built or deployed.

| File | What |
|---|---|
| `try_pod_review.py` | Kev rebalance: each pod's yes/no questions, the votes, and one action per case, checked against the right answers. It is a Python copy of the questions and votes in `../kev_rebalance.go`, so change both together. |
| `rebalance_request.json` | A live rebalance request from the Kind cluster; each case edits a copy of it. |

Run with Kev's System One API on `localhost:8009`, or set `KEV_URL`:

```bash
python3 try_pod_review.py            # every case: the action Kev's votes give vs the right one
python3 try_pod_review.py sweep      # each question's p(yes) as its number rises
python3 try_pod_review.py separate   # one call per pod vs one call per question
python3 try_pod_review.py move       # the move question as the gain rises
```

Tried and dropped: a caution sentence before each question ("A change restarts pods, so only change when it clearly helps."). It made Kev say yes to a busy node at 88% (limit 90%), and no to a memory request after an out-of-memory kill.

To refresh the request, take the newest one the AI Decision Service logged (it logs each full request at `debug`):

```bash
kubectl logs -n hiro-adaptive-orchestrator-system deploy/ai-decision-service | grep '"Full request received"' | tail -1 |
  python3 -c 'import json,sys; print(json.dumps(json.loads(json.loads(sys.stdin.read())["body"]), indent=1))' > rebalance_request.json
```
