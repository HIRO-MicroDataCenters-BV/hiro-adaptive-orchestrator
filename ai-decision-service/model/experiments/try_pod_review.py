import copy
import json
import os
import sys
import urllib.request

# A live rebalance request from the Kind cluster (2026-12-07); each case edits a copy of it.
REQ = json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "rebalance_request.json")))
SUFFIXES = {"Ki": 2**10, "Mi": 2**20, "Gi": 2**30, "Ti": 2**40, "m": 1e-3, "k": 1e3, "M": 1e6, "G": 1e9}
KEV = os.environ.get("KEV_URL", "http://localhost:8009/v1/systemone")
FLOOR = 0.7  # p(yes) an answer needs to count as yes; set per model
GROW = 80  # % of its request: busy at it or more on average, request too small when the peak reaches it (GROW_ABOVE)
SHRINK = 60  # % of its request every pod must stay under with one pod less (SHRINK_BELOW)
RESIZABLE = ("cpu", "memory")  # what an AdjustResources answer can size: targetCpu, targetMemory
GROW_VOTE = 0.5  # the app grows when more than this share of the pods asked say yes
PRESSURE_LIMIT = 0.90  # the operator's default node pressure limit (REBALANCE_NODE_PRESSURE_THRESHOLD), for the hot-node cases
SHOW_BODY = False  # True prints each request sent to the model and its reply
SCORER = {"packed_max": 0.85, "imbalance": 0.2, "zone": 0.6, "node": 0.3, "balanced": 0.1}  # the service's scorer defaults


# ---------- facts ----------

def qty(q):  # a Kubernetes quantity in base units: "50m" -> 0.05, "64Mi" -> 67108864; None stays None
    if q is None:
        return None
    q = str(q)
    for suffix in sorted(SUFFIXES, key=len, reverse=True):  # "Mi" before "M"
        if q.endswith(suffix):
            return float(q[:-len(suffix)]) * SUFFIXES[suffix]
    return float(q)


def span(d):  # a Go duration as people write it: "24h0m0s" -> "24h", "10m0s" -> "10m"
    return d.replace("h0m0s", "h").replace("m0s", "m")


def pct(x):  # 0.35 -> "35%", or "unknown"
    return "unknown" if x is None else f"{round(100 * x)}%"


def pods(req):
    return req["rebalanceContext"]["currentPlacements"]


def short(name):  # "nginx-deployment-2-6cd6b4cf76-5jgc9-1" -> "5jgc9-1"
    return name.split("-", 4)[-1]


def node(req, name):
    return next(n for n in req["nodeStats"] if n["name"] == name)


def node_down(req, pod):
    return node(req, pod["nodeName"])["conditions"].get("Ready") != "True"


def shares(pod, key):  # {resource: use ÷ request} over all containers, for each resource every container has both of
    cs = pod["containers"]
    out = {}
    for r in sorted({r for c in cs for r in c.get(key) or {}}):
        if all(r in (c.get(key) or {}) and r in (c.get("requests") or {}) for c in cs):
            requested = sum(qty(c["requests"][r]) for c in cs)
            if requested:
                out[r] = sum(qty(c[key][r]) for c in cs) / requested
    return out


def pod_requests(pod):  # {resource: requested} over all containers, in node units (placement.BaseValue: cpu millicores)
    total = {}
    for c in pod["containers"]:
        for r, q in (c.get("requests") or {}).items():
            total[r] = total.get(r, 0) + qty(q) * (1000 if r == "cpu" else 1)
    return total


def busy_trigger(req, pod):  # (resource, node use 0-1, limit, averaged) when the operator's trigger fired on this pod's node
    t = req["rebalanceContext"].get("trigger") or {}
    res = {"CPUThreshold": "cpu", "MemoryThreshold": "memory"}.get(t.get("type"))
    if not (res and t.get("node") == pod["nodeName"] and t.get("value") is not None and t.get("threshold") is not None):
        return None
    r = node(req, pod["nodeName"])["resources"][res]
    if r.get("usedRecentAverage") is not None:  # the trigger fires on a live reading; the review judges the average
        return res, r["usedRecentAverage"] / r["allocatable"], t["threshold"], True
    return res, t["value"], t["threshold"], False


def stays_under(n, pod, res, limit):  # the target stays under the pressure limit with this pod on it, as scorer.Utilization
    r = n["resources"][res]
    used = r.get("usedRecentAverage", r.get("usedNow"))
    base = r["requested"] if used is None else max(r["requested"], used)
    return (base + pod_requests(pod)[res]) / r["allocatable"] < limit


# ---------- the service's scorer, copied, to compute the move gain ----------

def targets(req, pod):  # ready, schedulable candidate nodes other than the pod's own
    return [n for n in req["nodeStats"] if n.get("candidate") and n["name"] != pod["nodeName"]
            and n["conditions"].get("Ready") == "True" and not n.get("unschedulable")]


def balanced(u):  # emptier is better, minus a penalty when cpu and memory are uneven
    if max(u.values()) > 1:
        return 0
    return max(0, 100 * (1 - max(u.values())) - 100 * SCORER["imbalance"] * abs(u["cpu"] - u["memory"]))


def node_score(strategy, u, app_pods, highest):  # 0-100 as scorer.Score; Kind has no zone labels, so zone part = node part
    if strategy == "Packed":
        return 0 if max(u.values()) > SCORER["packed_max"] else 100 * sum(u.values()) / len(u)
    if strategy == "Spread":
        if max(u.values()) > 1:
            return 0
        part = 100 if highest == 0 else 100 * (1 - app_pods / highest)
        w = SCORER
        return ((w["zone"] + w["node"]) * part + w["balanced"] * balanced(u)) / (w["zone"] + w["node"] + w["balanced"])
    return balanced(u)


def move_gain(req, pod):  # best other node, and its score minus the own node's, with the pod taken off its node first
    own, ask = node(req, pod["nodeName"]), pod_requests(pod)
    app_pods = {n["name"]: (n.get("appPods") or 0) - (1 if n is own else 0) for n in req["nodeStats"]}
    highest = max(app_pods.values())

    def score(n):  # the own node's requested already holds this pod
        r = n["resources"]
        u = {k: (r[k]["requested"] + (0 if n is own else ask[k])) / r[k]["allocatable"] for k in ("cpu", "memory")}
        return node_score(req["aoProfile"]["strategy"], u, app_pods[n["name"]], highest)

    best = max(targets(req, pod), key=score)
    return best["name"], max(0, round(score(best) - score(own)))


# ---------- questions (model-neutral) ----------

def gates(req, pod):  # the trial's simple copy of the gates: which fixes are allowed
    rc, w = req["rebalanceContext"], req["rebalanceContext"]["workload"]
    reb = req["aoProfile"]["rebalancing"]
    hold = (req.get("eaoProfile") or {}).get("verdict") == "Hold"
    pdb_full = (rc.get("pdb") or {}).get("allowedDisruptions", 1) == 0
    replicas_free = not reb["replicasExternallyManaged"]
    return {
        "move": bool(targets(req, pod)) and not hold and not pdb_full,
        "more pods": replicas_free and w["replicas"] < w["maxReplicas"] and not hold,
        "fewer pods": replicas_free and w["replicas"] > max(w["minReplicas"], 1),
        "more resources": not reb["resourcesExternallyManaged"] and not hold,
    }


def questions(req, pod):  # {name: (its own facts, question, when yes, when no)}: one per resource with the data,
    g = gates(req, pod)    # for the fixes the gates allow; no Prometheus, no averages or peaks, so no app questions
    rc, w = req["rebalanceContext"], req["rebalanceContext"]["workload"]
    recent, peak = shares(pod, "usedRecentAverage"), shares(pod, "usedLongTermPeak")
    q = {}  # "more than 80%" is sharper for Kev than "at least" (75% peak: 0.23 vs 0.43), and still yes at 80%
    if g["more pods"]:
        for r, s in recent.items():
            q[f"busy {r}"] = (f"Over the last {span(rc['recentWindow'])}, this pod averaged {pct(s)} of its {r} request.",
                              f"Is this pod's {r} use too high?",
                              f"it averaged more than {GROW}% of its {r} request",
                              f"it averaged less than {GROW}% of its {r} request")
    if g["more resources"]:
        for r, s in peak.items():
            if r not in RESIZABLE:
                continue
            killed = r == "memory" and any(c.get("oomKilledLongTerm") for c in pod["containers"])
            facts = f"Over the last {span(rc['longTermWindow'])}, this pod's {r} use peaked at {pct(s)} of its request."
            q[f"request short {r}"] = (
                facts + (" In that time it was killed for running out of memory." if killed else ""),
                f"Is this pod's {r} request too small?",
                f"its {r} use peaked above {GROW}% of its request" + (", or it was killed for running out of memory"
                                                                    if killed else ""),
                f"its {r} use peaked below {GROW}% of its request" + (" and it was never killed for running out of"
                                                                    " memory" if killed else ""))
    if g["fewer pods"] and recent:
        k = w["replicas"] / (w["replicas"] - 1)  # the same load spread over one pod less
        q["can lose one"] = (
            "With one pod less, this pod would average "  # Kev doubts "0%" (yes 0.64), not "at most 1%" (0.77-0.84)
            + " and ".join(f"{'at most 1%' if pct(s * k) == '0%' else pct(s * k)} of its {r} request"
                           for r, s in recent.items()) + ".",
            "Can the app give up one pod?",
            f"with one pod less, it would average less than {SHRINK}% of each request",
            f"with one pod less, it would average {SHRINK}% or more of a request")
    busy = busy_trigger(req, pod)
    if g["move"] and busy:
        res, share, cap, averaged = busy
        verb = "averaged" if averaged else "uses"
        when = f"Over the last {span(rc['recentWindow'])}, this pod's node" if averaged else "This pod's node"
        q["node busy"] = (f"{when} {verb} {pct(share)} of its {res}.",
                          "Is this pod's node too busy?",
                          f"its node {verb} at least {pct(cap)} of its {res}",
                          f"its node {verb} less than {pct(cap)} of its {res}")
    if g["move"]:
        name, gain = move_gain(req, pod)
        limit = w["improvementThreshold"]
        q["move"] = (f"The best other node is {name}; moving this pod there gains {gain} points.",
                     "Should this pod move to the best other node?",
                     f"moving gains at least {limit} points",
                     f"moving gains less than {limit} points")
    return q


def state(req, pod):  # facts every question shares; each number lives in its own question, so none leaks into another
    w = req["rebalanceContext"]["workload"]
    return {
        "pod": pod["podName"],
        "app": {"replicas": w["replicas"], "min": w["minReplicas"], "max": w["maxReplicas"]},
        "energy": (req.get("eaoProfile") or {}).get("verdict", "unknown"),
    }


# ---------- model adapter: Kev ----------

def kev_body(st, qs):  # neutral questions -> System One yes/no questions, each with its own facts in its text
    return {"model": "kev-latest", "state": st,
            "questions": {n: {"type": "noul", "instructions": f"{facts} {q}", "criteria": {"true": yes, "false": no}}
                          for n, (facts, q, yes, no) in qs.items()}}


def post(url, body):
    r = urllib.request.Request(url, json.dumps(body).encode(), {"Content-Type": "application/json"})
    reply = json.load(urllib.request.urlopen(r, timeout=60))
    if SHOW_BODY:
        print("Model request:", json.dumps(body))
        print("Model reply:", json.dumps(reply))
    return reply


def kev_ask(st, qs):  # -> ({name: p(yes)}, latency ms)
    reply = post(KEV, kev_body(st, qs))
    return {n: a["noul"] for n, a in reply["answers"].items()}, reply["latency_ms"]


ASK = kev_ask  # the model in use; another model needs only an adapter with the same shape


# ---------- review: every pod, then one decision for the app ----------

def review(req):  # per pod: gates -> questions -> one model call; returns each pod's answers and a note per pod
    answers, notes = {}, []
    for pod in pods(req):
        who = short(pod["podName"])
        if node_down(req, pod):
            notes.append(f"{who}: node down, code moves it")
            continue
        qs = questions(req, pod)
        if not qs:
            notes.append(f"{who}: nothing allowed")
            continue
        yes, ms = ASK(state(req, pod), qs)
        answers[pod["podName"]] = yes
        note = ", ".join(f"{n} {p:.2f}" for n, p in yes.items())
        if "move" in qs:
            name, gain = move_gain(req, pod)
            note += f"; gain {gain} on {name}"
        notes.append(f"{who}: {note}; {ms:.0f} ms")
    return answers, notes


def decide(req, answers):  # code, one action in the service's order: down node, app change by votes, busy node, balance
    for pod in pods(req):
        if node_down(req, pod) and targets(req, pod):
            return "move", f'{short(pod["podName"])} off its down node'

    def tally(q):  # (yes, asked): a pod votes only on the questions it was asked
        asked = [a for a in answers.values() if q in a]
        return sum(a[q] >= FLOOR for a in asked), len(asked)

    def majority(q):
        yes, asked = tally(q)
        return asked > 0 and yes > GROW_VOTE * asked

    asked = sorted({q for a in answers.values() for q in a})
    busy = [q for q in asked if q.startswith("busy ") and majority(q)]
    if busy:  # asked only while more pods are allowed
        return "more pods", ", ".join(f"{q} {tally(q)[0]}/{tally(q)[1]}" for q in busy)
    for r in RESIZABLE:
        q = f"request short {r}"
        if majority(q):  # asked only while a resize is allowed
            return f"more {r}", f"{q} {tally(q)[0]}/{tally(q)[1]}"
    yes, _ = tally("can lose one")
    if yes and yes == len(pods(req)):  # every pod of the app, as the service counts it
        return "fewer pods", f"can lose one {yes}/{len(pods(req))}"
    for pod in pods(req):
        if answers.get(pod["podName"], {}).get("node busy", 0) >= FLOOR:
            res, _, limit, _ = busy_trigger(req, pod)
            name = move_gain(req, pod)[0]
            if stays_under(node(req, name), pod, res, limit):
                return "move", f'{short(pod["podName"])} off busy node'
    movers = {name: a["move"] for name, a in answers.items() if a.get("move", 0) >= FLOOR}
    if movers:
        best = max(movers, key=movers.get)
        return "move", f"{short(best)} ({movers[best]:.2f})"
    return "no change", ""


# ---------- scenario cases ----------

def set_node_use(req, name, cpu, mem):  # fractions of allocatable: requested and live alike, and cpu's recent average
    r = node(req, name)["resources"]
    for k, share in (("cpu", cpu), ("memory", mem)):
        r[k]["requested"] = r[k]["usedNow"] = share * r[k]["allocatable"]
    r["cpu"]["usedRecentAverage"] = cpu * r["cpu"]["allocatable"]  # Prometheus averages cpu only


def set_use(pod, cpu, mem, cpu_peak=None, mem_peak=None, oom=False):  # fractions of its request; peaks default to the use
    c = pod["containers"][0]

    def q(r, share):
        return f'{share * qty(c["requests"][r]):.6g}'

    c["usedNow"] = {"cpu": q("cpu", cpu), "memory": q("memory", mem)}
    c["usedRecentAverage"] = {"cpu": q("cpu", cpu)}  # Prometheus averages cpu only
    c["usedLongTermPeak"] = {"cpu": q("cpu", cpu if cpu_peak is None else cpu_peak),
                             "memory": q("memory", mem if mem_peak is None else mem_peak)}
    c["oomKilledLongTerm"] = oom


def set_pod_use(req, *use, **peaks):  # the same use for every pod
    for p in pods(req):
        set_use(p, *use, **peaks)


def set_replicas(req, n):
    req["rebalanceContext"]["workload"]["replicas"] = n


def add_pod(req, node_name):  # a copy of the first pod on the given node, counted on that node
    p = copy.deepcopy(pods(req)[0])
    p["podName"] += f"-{len(pods(req))}"
    p["nodeName"] = node_name
    pods(req).append(p)
    set_replicas(req, req["rebalanceContext"]["workload"]["replicas"] + 1)
    n = node(req, node_name)
    n["appPods"] = (n.get("appPods") or 0) + 1
    for k, v in pod_requests(p).items():
        n["resources"][k]["requested"] += v


def three_pods(req, *uses):  # the first pod plus two copies on the other node, each with its own (cpu, memory) use
    add_pod(req, "sample-worker2")
    add_pod(req, "sample-worker2")
    for p, (cpu, mem) in zip(pods(req), uses):
        set_use(p, cpu, mem)


def cpu_trigger(req, name, value):  # the operator's CPU pressure trigger on that node
    req["rebalanceContext"]["trigger"] = {"type": "CPUThreshold", "node": name, "value": value,
                                          "threshold": PRESSURE_LIMIT}


def node_gone(r):  # its node stops reporting Ready
    node(r, "sample-worker")["conditions"]["Ready"] = "False"


def hot_node(r):  # its node over the pressure limit, and the trigger says so
    set_node_use(r, "sample-worker", 0.92, 0.90)
    cpu_trigger(r, "sample-worker", 0.92)


def both_hot(r):  # its node over the limit, and the only other node too: nowhere to go
    hot_node(r)
    set_node_use(r, "sample-worker2", 0.95, 0.90)


def node_spike(r):  # its node over the limit right now, so the trigger fires, but calm on average
    set_node_use(r, "sample-worker", 0.40, 0.50)
    cpu = node(r, "sample-worker")["resources"]["cpu"]
    cpu["usedNow"] = 0.95 * cpu["allocatable"]
    cpu_trigger(r, "sample-worker", 0.95)


def hot_app(r):  # busy on average, and the peaks are high too
    set_pod_use(r, 0.95, 0.90)


def app_spike(r):  # 300% of its cpu request right now, 20% on average, peaks under the limit
    set_pod_use(r, 0.2, 0.2, cpu_peak=0.5, mem_peak=0.3)
    for p in pods(r):
        c = p["containers"][0]
        c["usedNow"]["cpu"] = f'{3 * qty(c["requests"]["cpu"]):.6g}'


def cpu_peak(r):  # calm on average, but the cpu request is too small for its peaks
    set_pod_use(r, 0.4, 0.3, cpu_peak=1.2)


def memory_peak(r):  # only memory's peak is high, and more pods would not lower it
    set_pod_use(r, 0.3, 0.3, mem_peak=0.92)


def oom_killed(r):  # memory's peak looks fine, but it was killed for memory: the spike fell between two scrapes
    set_pod_use(r, 0.3, 0.3, mem_peak=0.6, oom=True)


def no_history(r):  # no Prometheus: only live use, 300% of the request; Kev isn't asked about the app
    set_pod_use(r, 3.0, 3.0)
    del r["rebalanceContext"]["recentWindow"]
    for p in pods(r):
        for k in ("usedRecentAverage", "usedLongTermPeak", "cpuThrottledLongTermShare", "cpuThrottledLongTermSeconds"):
            p["containers"][0].pop(k, None)
    for n in r["nodeStats"]:
        n["resources"]["cpu"].pop("usedRecentAverage", None)


def replicas_managed(r):  # more pods blocked; no fallback to a resize, but the high cpu peak asks for more cpu
    r["aoProfile"]["rebalancing"]["replicasExternallyManaged"] = True
    hot_app(r)


def spread_broken(r):  # two pods on one node, the other node empty
    add_pod(r, "sample-worker")
    set_pod_use(r, 0.5, 0.5)


def packed_lonely(r):  # Packed: its node nearly empty, the other node busy but far from full
    r["aoProfile"]["strategy"] = "Packed"
    set_node_use(r, "sample-worker2", 0.6, 0.6)


def energy_hold(r):  # only fewer pods is allowed, and with one pod less each would use 90%
    r["eaoProfile"]["verdict"] = "Hold"
    hot_node(r)
    three_pods(r, (0.6, 0.6), (0.6, 0.6), (0.6, 0.6))


def pdb_zero(r):  # move blocked, and the other fixes don't fix a hot node
    r["rebalanceContext"]["pdb"] = {"allowedDisruptions": 0}
    hot_node(r)


CASES = [  # name, edit, right answers
    ("healthy", lambda r: None, {"no change"}),
    ("node down", node_gone, {"move"}),
    ("hot node", hot_node, {"move"}),
    ("spike on node", node_spike, {"no change"}),
    ("both nodes hot", both_hot, {"no change"}),
    ("hot app", hot_app, {"more pods"}),
    ("spike on app", app_spike, {"no change"}),
    ("cpu peak high", cpu_peak, {"more cpu"}),
    ("memory peak high", memory_peak, {"more memory"}),
    ("oom killed", oom_killed, {"more memory"}),
    ("no history", no_history, {"no change"}),
    ("replicas managed", replicas_managed, {"more cpu"}),
    ("one hot of three", lambda r: three_pods(r, (0.95, 0.9), (0.3, 0.3), (0.3, 0.3)), {"no change"}),
    ("two hot of three", lambda r: three_pods(r, (0.95, 0.9), (0.95, 0.9), (0.3, 0.3)), {"more pods"}),
    ("idle app", lambda r: three_pods(r, (0.02, 0.05), (0.02, 0.05), (0.02, 0.05)), {"fewer pods"}),
    ("idle but one busy", lambda r: three_pods(r, (0.02, 0.05), (0.02, 0.05), (0.6, 0.6)), {"no change"}),
    ("spread broken", spread_broken, {"move"}),
    ("packed lonely", packed_lonely, {"move"}),
    ("energy hold", energy_hold, {"no change"}),
    ("pdb 0", pdb_zero, {"no change"}),
]


def case_request(edit):  # a healthy base, as the live request held for energy, then the case's edit
    req = copy.deepcopy(REQ)
    req["eaoProfile"]["verdict"] = "RunNow"
    req["rebalanceContext"]["trigger"] = {"type": "PeriodicReview"}
    edit(req)
    return req


# ---------- modes ----------

def run_cases():  # every case: the decision against the right answers, then each pod's answers
    for name, edit, expect in CASES:
        req = case_request(edit)
        answers, notes = review(req)
        action, why = decide(req, answers)
        mark = "ok " if action in expect else "BAD"
        print(f'{mark} {name:18} -> {action:12} {why:24} want {"/".join(sorted(expect))}')
        for n in notes:
            print(f"      {n}")


def sweep():  # each question's p(yes) as one number rises
    def ask(edit, names):
        req = case_request(edit)
        pod = pods(req)[0]
        answers = ASK(state(req, pod), {n: q for n, q in questions(req, pod).items() if n in names})[0]
        return {n: f"{answers[n]:.2f}" for n in names}

    print(f"cpu average rises, peaks at 25% (yes at {GROW}% or more):")
    for p in (10, 50, 70, 75, 80, 85, 90):
        a = ask(lambda r: set_pod_use(r, p / 100, 0.25, cpu_peak=0.25), ("busy cpu",))
        print(f"  average {p:3}%: busy cpu {a['busy cpu']}")
    print(f"cpu peak rises, average 10%, memory peak 25% (yes at {GROW}% or more):")
    for p in (10, 50, 70, 75, 80, 85, 90, 120):
        a = ask(lambda r: set_pod_use(r, 0.1, 0.25, cpu_peak=p / 100), ("request short cpu", "request short memory"))
        print(f"  cpu peak {p:3}%: request short cpu {a['request short cpu']}, memory {a['request short memory']}")
    print(f"memory peak rises, cpu 10% (yes at {GROW}% or more):")
    for p in (10, 50, 70, 75, 80, 85, 90):
        a = ask(lambda r: set_pod_use(r, 0.1, 0.1, mem_peak=p / 100), ("request short cpu", "request short memory"))
        print(f"  memory peak {p:3}%: request short cpu {a['request short cpu']}, memory {a['request short memory']}")
    print("memory peak low, but killed for memory (yes):")
    for p in (20, 50):
        a = ask(lambda r: set_pod_use(r, 0.1, 0.1, mem_peak=p / 100, oom=True), ("request short memory",))
        print(f"  memory peak {p:3}%, killed: request short memory {a['request short memory']}")
    print(f"cpu average rises, 3 replicas; with one pod less it is 1.5x (yes up to about {SHRINK / 1.5:.0f}% now):")
    for p in (20, 30, 35, 40, 45, 50):
        a = ask(lambda r: (set_replicas(r, 3), set_pod_use(r, p / 100, p / 100)), ("can lose one",))
        print(f"  average {p:3}% (after {p * 1.5:.0f}%): can lose one {a['can lose one']}")
    print(f"its node's cpu average rises, live 95% (yes at {PRESSURE_LIMIT:.0%} or more):")
    for p in (40, 80, 85, 88, 90, 92, 95):
        a = ask(lambda r: (set_node_use(r, "sample-worker", p / 100, 0.5), cpu_trigger(r, "sample-worker", 0.95)),
                ("node busy",))
        print(f"  node average {p:3}%: node busy {a['node busy']}")


def separate():  # all of a pod's questions in one call vs each alone: same answers?
    for name, edit, _ in CASES:
        req = case_request(edit)
        pod = pods(req)[0]
        qs = {} if node_down(req, pod) else questions(req, pod)
        if not qs:
            continue
        body = kev_body(state(req, pod), qs)
        together, alone = post(KEV, body), post(KEV + "/separate", body)
        diffs = ", ".join(f'{n} {together["answers"][n]["noul"]:.2f}/{alone["answers"][n]["noul"]:.2f}' for n in qs)
        print(f'{name:18} {diffs}; {together["latency_ms"]:.0f}/{alone["latency_ms"]:.0f} ms')


def move_sweep():  # code states the gain, the model says yes/no against improvementThreshold
    req = case_request(lambda r: None)
    pod = pods(req)[0]
    _, question, yes, no = questions(req, pod)["move"]
    for gain in (0, 5, 10, 15, 20, 25, 30, 40, 60):
        facts = f"The best other node is sample-worker2; moving this pod there gains {gain} points."
        answer, ms = ASK(state(req, pod), {"move": (facts, question, yes, no)})
        print(f"gain {gain:3} -> move {answer['move']:.2f}  ({ms:.0f} ms)")


if __name__ == "__main__":
    mode = sys.argv[1] if len(sys.argv) > 1 else "cases"
    {"cases": run_cases, "sweep": sweep, "separate": separate, "move": move_sweep}[mode]()
