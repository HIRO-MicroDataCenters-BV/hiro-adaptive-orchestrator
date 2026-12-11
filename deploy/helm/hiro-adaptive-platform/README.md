# hiro-adaptive-platform

Umbrella Helm chart for the full HIRO Adaptive Orchestrator stack: the
operator (as a local subchart dependency on `dist/chart`), the pod-mutating
webhook, a custom scheduler (plugin or extender — pick one) and an opt-in mock
decision agent for demos. Cluster prerequisites (cert-manager, metrics-server,
Prometheus) are their own releases — see [Cluster prerequisites](#cluster-prerequisites).

It is an additive, parallel path to `deploy/scripts/deploy_full_stack.sh` — see
[When to use this vs. the shell script](#when-to-use-this-vs-deploy_full_stacksh)
below.

## Requirements

- Helm >= 3.14 (Helm v4 works).
- `kubectl` and a reachable cluster for anything beyond `helm
  lint`/`helm template`.

No post-renderer, plugin or second install pass is needed: one `helm upgrade
--install` brings up everything that is enabled (see [One install](#one-install)).

## Quick start

```sh
# Render only, no cluster needed
make helm-platform-lint
make helm-platform-template

# Regression-check helm lint/template across representative value combos
make helm-platform-template-check

# Install/upgrade against your current kube-context
make helm-platform-deploy

# Status / uninstall
make helm-platform-status
make helm-platform-uninstall
```

Override any value with `HELM_EXTRA_ARGS`, e.g.:

```sh
HELM_EXTRA_ARGS="--set scheduler.mode=plugin --set scheduler.plugin.image.tag=v0.1.0 --set webhook.enable=true" \
  make helm-platform-deploy
```

Or use `helm` directly against `deploy/helm/hiro-adaptive-platform` with a
`-f custom-values.yaml` — everything below is a plain Helm chart, the
Makefile targets are just convenience wrappers.

## One install

Everything the stack needs from itself is computed at render time, so
operator, scheduler, webhook and decision agent go up together:

- The scheduler plugin's PlacementServer URL defaults to the operator's own
  Service, whose name the chart derives from the release name
  (`_helpers.tpl`). Set `scheduler.plugin.placementServer.url` only to point
  elsewhere.
- The webhook's TLS certificate is generated in-chart (`webhook.tls.mode:
  helm`), so no cert-manager has to exist first.
- `ENABLE_WEBHOOKS` and `HIRO_SCHEDULER_NAME` are rendered from
  `webhook.enable` and `scheduler.plugin.schedulerName`.

Typical demo install, one command:

```sh
helm upgrade --install hiro deploy/helm/hiro-adaptive-platform -n hiro-system --create-namespace --wait \
  --set mockAgent.enable=true \
  --set scheduler.mode=plugin --set scheduler.plugin.image.tag=<tag> \
  --set webhook.enable=true
kubectl apply -k config/samples/   # optional demo apps + profiles, never Helm-owned
```

## What gets deployed

| Component | Value that enables it | Notes |
|---|---|---|
| Operator (CRD, RBAC, manager Deployment) | `hiro-operator.enabled` (default `true`) | Local `file://../../../dist/chart` dependency, aliased `hiro-operator`. Never hand-edited — it's kubebuilder-generated and gets wiped on every `kubebuilder edit --plugins=helm/v2-alpha` regen. |
| Pod-mutating webhook | `webhook.enable` | Requires `scheduler.mode: plugin` — enforced by a `fail()` check at render time (see [Webhook requires the scheduler plugin](#webhook-requires-the-scheduler-plugin)). |
| Webhook serving certificate | `webhook.tls.mode` (`helm` default, `certManager`, `existingSecret`) | `helm` generates a self-signed CA + cert in-chart and keeps it across upgrades. `certManager` needs cert-manager installed beforehand. See [Webhook TLS](#webhook-tls). |
| Scheduler plugin (standalone scheduler Deployment) | `scheduler.mode: plugin` | Pods opt in via `spec.schedulerName` — the webhook sets this automatically, or you can set it by hand without the webhook. |
| Scheduler extender (patches the cluster's kube-scheduler) | `scheduler.mode: extender` | Affects every pod via the default scheduler. Privileged hook Jobs — see [Scheduler extender privileges](#scheduler-extender-privileges). |
| AI Decision Service | `aiDecisionService.enable` (default `true`) | The operator's decision agent. Code decides until a model is set ([decision models](../../../docs/decision-models.md)). Image tag defaults to `v<appVersion>`. |
| Mock decision agent | `mockAgent.enable` | Demo/eval only; replaces the AI Decision Service when on. To use your own agent, turn both off and set `hiro-operator.config.DECISION_AGENT_URL`. |

## Values reference

Full comments live in `values.yaml` itself; this is the shape, grouped the
same way.

### `hiro-operator` — the operator subchart

```yaml
hiro-operator:
  enabled: true
  config:                       # one key per environment variable main.go reads
    DECISION_AGENT_URL: http://mock-decision-agent:8080
    REBALANCE_MIN_CPU: 50m
    # ...
  manager:
    env: []                     # must stay empty — see below
```

`config` is a map, so Helm merges it key by key. Change one setting and every
other key keeps its default:

```sh
--set hiro-operator.config.REBALANCE_MIN_CPU=100m
```

The map is rendered into the `hiro-operator-config` ConfigMap
(`templates/operator/configmap.yaml`) and loaded into the operator pod with
`envFrom`, so `cmd/main.go` still just reads environment variables. A hash of
the map is passed as the ignored `--config-checksum` flag, so editing a key
rolls the pod. Notes:

- Use `--set-string` for values that look like numbers or booleans
  (`--set-string hiro-operator.config.REBALANCE_MAX_REPLICAS=10`), and
  escape commas in `--set` values.
- Do not put entries in `hiro-operator.manager.env` (or `envOverrides`): an
  inline entry would silently beat the ConfigMap, so the chart fails the
  render if either is non-empty.
- `ENABLE_WEBHOOKS` and `HIRO_SCHEDULER_NAME` are derived from `webhook.enable`
  and `scheduler.plugin.schedulerName`; setting them in `config` has no
  effect. Changing either on an existing release does not alter the pod spec,
  so run `kubectl rollout restart` on the operator Deployment afterwards.
- `PLACEMENT_SERVER_PORT` must stay `:8090`: the placement Service comes from
  the generated subchart with that port fixed.
- Removing a key (`--set hiro-operator.config.KEY=null`) falls back to the
  operator's built-in default. `DECISION_AGENT_URL` has none and is required.

### `mockAgent`

```yaml
mockAgent:
  enable: false
  serviceName: mock-decision-agent
  port: 8080
  image: python:3.11-slim
  resources: { ... }
```

`serviceName` and `port` are both safely renameable — everything (Service,
container port, the mock server's own listener) is templated from them.
**Except**: if you rename `serviceName`/`port`, update
`hiro-operator.config.DECISION_AGENT_URL` to match — that URL is a plain
string in the values, not derived from these (Helm's `values.yaml` can't
template itself, so there's no way to compute it automatically).

### `webhook`

```yaml
webhook:
  enable: false
  excludeNamespaces: [kube-system, kube-public, kube-node-lease]
  tls:
    mode: helm        # helm | certManager | existingSecret
    validityDays: 3650
    caBundle: ""      # only for existingSecret
```

Requires `scheduler.mode: plugin` (see
[Webhook requires the scheduler plugin](#webhook-requires-the-scheduler-plugin));
both can be set in the same install. See [Webhook TLS](#webhook-tls) for the
three `tls.mode` values.

### `scheduler`

```yaml
scheduler:
  mode: none   # none | plugin | extender
  plugin:
    schedulerName: hiro-scheduler
    image: { repository: ..., tag: "", pullPolicy: IfNotPresent }
    replicas: 1
    imagePullSecrets: []
    resources: { ... }
    placementServer: { url: "", path: ..., filterPath: ..., timeoutSeconds: 8 }
  extender:
    images: { kubectl: ..., patcher: ... }
    placementServer: { port: 8090, filterVerb: ..., prioritizeVerb: ..., weight: 5, ... }
```

`scheduler.plugin.image.tag` has no default and is `required` — there is no
published release cadence for the scheduler image to guess from. Leaving it
unset fails the render loudly instead of deploying something broken.

`placementServer.url` is optional: empty means the operator's own placement
Service, named from the release by `_helpers.tpl`. Set it only for an
external PlacementServer.

`scheduler.extender` needs no URL — its hook Jobs resolve the Service by
label selector at install/upgrade time, when they have real cluster access
(see [Scheduler extender](#scheduler-extender-privileges)).

### Samples (not in this chart)

The demo profiles and nginx apps live in `config/samples/` and are applied
with `kubectl apply -k config/samples/` after install
(`deploy_full_stack_with_helm.sh` does this when `DEPLOY_SAMPLES=true`).
They stay out of Helm because other repos (e.g. EAO) create the same apps,
and a Helm-owned copy would conflict with theirs on upgrade.

## Worked examples

**Operator only (defaults):**

```sh
make helm-platform-deploy
```

**Operator + scheduler plugin + auto-mutating webhook:**

```sh
HELM_EXTRA_ARGS="\
  --set scheduler.mode=plugin \
  --set scheduler.plugin.image.tag=v0.1.0 \
  --set webhook.enable=true" \
  make helm-platform-deploy
```

**Operator + scheduler extender (no custom scheduler pod needed):**

```sh
HELM_EXTRA_ARGS="--set scheduler.mode=extender" make helm-platform-deploy
```

**Demo/eval on Kind — monitoring and metrics-server first, then mock agent and samples:**

```sh
helmfile -f deploy/helm/prerequisites/helmfile.yaml -l name=monitoring -l name=metrics-server sync
HELM_EXTRA_ARGS="--set mockAgent.enable=true --set hiro-operator.prometheus.enabled=true" \
  make helm-platform-deploy
kubectl apply -k config/samples/
```

## Migrating from the two-pass chart

Earlier versions listed the operator's settings as `hiro-operator.manager.env`
(a list) and needed a Helm post-renderer plus a second `helm upgrade` for the
scheduler and webhook. To move an existing release:

1. Drop `--post-renderer ...` and `--reuse-values` from your command; uninstall
   the plugin with `helm plugin uninstall hiro-adaptive-platform-postrenderer`.
2. Move every `hiro-operator.manager.env` / `envOverrides` entry you customised
   to `hiro-operator.config.<NAME>` (a map). The chart refuses to render while
   the old keys are non-empty.
3. Replace `webhook.certManager.enable=true` with `webhook.tls.mode=certManager`,
   or drop it to get the in-chart certificate. The webhook Secret
   `webhook-server-cert` keeps its name; if cert-manager owned it, delete it
   before the first upgrade in `helm` mode so the chart can create its own.
4. `scheduler.plugin.placementServer.url` can be removed.

## Migrating profiles to `triggerConditions` fields

`spec.rebalancing.triggerConditions` was a list of names. It is now one true/false field per trigger:

```yaml
triggerConditions:    # before: [CPUThreshold, NodeFailure]
  cpuThreshold: true
  nodeFailure: true
```

Right after upgrading, apply every `OrchestrationProfile` again in the new form. Until the last
old one is replaced, the operator can't list any profile, so none of them is reconciled. The old
ones show a `[...]` list here:

```bash
kubectl get orchestrationprofiles -o custom-columns=NAME:.metadata.name,TRIGGERS:.spec.rebalancing.triggerConditions
```

## Webhook requires the scheduler plugin

`webhook.enable=true` fails the render if `scheduler.mode` isn't `plugin`.
This isn't an arbitrary restriction: the webhook's only job is setting
`spec.schedulerName` on new pods. With `scheduler.mode: none`, nothing ever
claims that name and mutated pods stick `Pending` forever. With
`scheduler.mode: extender`, the *default* scheduler already handles every
pod via the extender patch, so setting `schedulerName` would misroute them
away from it instead. `deploy/scripts/deploy_full_stack.sh` has the same coupling —
its webhook phase has no independent toggle at all, it's driven 1:1 by
whether the scheduler plugin is being deployed.

## Webhook TLS

`webhook.tls.mode` picks where the serving certificate comes from:

- **`helm`** (default) — the chart generates a self-signed CA and certificate
  (`genCA`/`genSignedCert`), stores them in the `webhook-server-cert` Secret
  and injects the CA as the webhook's `caBundle`. On `helm upgrade` the
  existing Secret is read back with `lookup` and reused, so the CA stays
  stable. Nothing else has to be installed, which is what makes a single
  install possible. There is no automatic rotation: it is valid for
  `validityDays` (default 10 years); delete the Secret and `helm upgrade` to
  reissue. `helm template` has no cluster to look up, so it prints a fresh
  certificate each time.
- **`certManager`** — a cert-manager `Issuer` + `Certificate`, rotated
  automatically. cert-manager must already be running, since its CRDs must
  exist before the `Issuer`/`Certificate` that use them: install it first as
  its own release (see [Cluster prerequisites](#cluster-prerequisites)). The
  Secret carries Helm's ownership marks, so switching back to `helm` later is a
  plain upgrade.
- **`existingSecret`** — you supply a `webhook-server-cert` Secret (`tls.crt`,
  `tls.key`) and the base64 CA in `webhook.tls.caBundle`.

The operator pod always mounts `webhook-server-cert` as an optional volume
and passes `--webhook-cert-path`; both are inert until `ENABLE_WEBHOOKS=true`
registers the webhook, because controller-runtime only starts its webhook
server then. That is why no post-render patching is needed.

## Scheduler extender privileges

Extender mode (`scheduler.mode: extender`) mutates
`/etc/kubernetes/manifests/kube-scheduler.yaml` on the control-plane node —
state outside anything Helm's release tracking can see. This needs
meaningfully more privilege than the rest of this chart:

- A **prep** Job (ordinary RBAC): `get`/`list` on Services in this
  release's namespace, `get`/`create`/`update`/`delete` on ConfigMaps and
  `get`/`list`/`watch` on Pods in `kube-system`.
- **Patch** and **restore** Jobs: `privileged: true`, scheduled onto the
  control-plane node (`nodeSelector`/tolerations), with `hostPath` mounts of
  `/etc/kubernetes/manifests` and `/etc/kubernetes`. These make no
  Kubernetes API calls at all — the privilege is for direct node filesystem
  access, not RBAC.
- A **verify** Job polls for the patched kube-scheduler pod to come back
  healthy with the new `--config` flag; a **restore** Job (running as
  `pre-delete` when uninstalling from extender mode, or `pre-upgrade` when
  switching *away* from it) puts the original static manifest back,
  tolerantly no-op-ing if no backup is present.

This is unusually broad access for a Helm chart. Review
`templates/scheduler-extender/` before granting it in a shared cluster.

## Cluster prerequisites

This chart installs only HIRO. cert-manager (only for
`webhook.tls.mode=certManager`), metrics-server and Prometheus
(kube-prometheus-stack) are each their own Helm release, with chart, version
and values listed in [`deploy/helm/prerequisites/helmfile.yaml`](../prerequisites/helmfile.yaml).
Install the ones your cluster doesn't already have:

```sh
helmfile -f deploy/helm/prerequisites/helmfile.yaml -l name=metrics-server sync   # one
helmfile -f deploy/helm/prerequisites/helmfile.yaml sync                          # all
```

- **Why separate releases:** switching one on later is its own first install,
  so its CRDs come with it, and uninstalling this chart leaves it in place.
- **Already in the cluster:** cert-manager and metrics-server fail loudly
  (Helm's ownership check names the owner). Prometheus doesn't: it installs a
  second stack beside yours, so install it only when the cluster has no
  Prometheus operator.
- **metrics-server values** set `--kubelet-insecure-tls`, which is for
  Kind/minikube/k3d only.
- **Moving from the old bundled chart** (`prerequisites.*.enable`): upgrade
  this chart first, which removes the bundled copies, then install the
  releases. The bundled cert-manager's CRDs stay behind, still owned by this
  release; take them over once with
  `helmfile -f deploy/helm/prerequisites/helmfile.yaml -l name=cert-manager sync --take-ownership`.

## CRDs and uninstalling

The `OrchestrationProfile` CRD is templated (not Helm's native `crds/`
directory) so schema changes flow through on `helm upgrade` automatically,
and carries `"helm.sh/resource-policy": keep` so `helm uninstall` leaves it
in place. To remove it once nothing needs it anymore:

```sh
kubectl delete crd orchestrationprofiles.orchestration.hiro.io
```

## Verification and CI

Three ways to exercise this chart end-to-end, beyond `helm lint`/`helm
template`:

- **`deploy/scripts/deploy_full_stack_with_helm.sh`** — local, against a Kind cluster.
  Regenerates `dist/chart` from source, builds the operator + scheduler
  images, loads them into Kind (no registry needed), installs the switched-on
  [cluster prerequisites](#cluster-prerequisites) with helmfile and the stack
  with one `helm upgrade --install`, and health-checks the result. Writes a standalone
  kubeconfig to `.kind-kubeconfig-<cluster-name>.yaml` and prints it.
  No `GITHUB_PAT_TOKEN`/registry needed — images build and load locally.
  Options: `KIND_CLUSTER_NAME`, `SCHED_K8S_VERSION`, `HELM_NAMESPACE`,
  `HELM_PLATFORM_RELEASE`, `SCHED_NAME`, `SCHEDULER_MODE`,
  `USE_MOCK_AGENT`, `DEPLOY_SAMPLES`, `DEPLOY_CERT_MANAGER`, `DEPLOY_PROMETHEUS`, `DEPLOY_METRICS_SERVER` and
  `OTLP_ENDPOINT` to pick which components get deployed. Usage:
  `deploy/scripts/deploy_full_stack_with_helm.sh [deploy|clean|destroy]` — `clean`
  uninstalls the release and keeps the cluster, `destroy` deletes it.
- **`.github/workflows/platform-verify-chart.yml`** — same idea in CI, on
  every push/PR, against a throwaway Kind cluster created inside the job.
  Runs a manifests-drift check first (fails if `dist/chart`/`config`/`api`
  are out of date with the source), then `helm lint`/`helm
  template-check`/the same single-install deploy.
- **`.github/workflows/platform-deploy-chart.yml`** — deploys to a real
  target cluster. Runs on push to `main`, or manually via "Run workflow".
  Builds and pushes images to GHCR, then deploys using a kubeconfig from the
  `TARGET_KUBECONFIG` repo secret. See the file's own header comment for the
  full list of repo Secrets/Variables it reads.

## When to use this vs. `deploy_full_stack.sh`

`deploy/scripts/deploy_full_stack.sh` is the faster path to a working demo cluster:
every knob is scriptable in one imperative run, it auto-skips installing a
component that already exists, and it self-heals a previously failed
install. This chart trades those conveniences for repeatable, upgradeable
installs through standard Helm tooling (`helm upgrade`, `helm rollback`,
values files instead of exported shell variables). Neither replaces the
other — pick the shell script for a quick throwaway cluster, this chart for
anything you intend to keep upgrading.
