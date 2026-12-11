# Project Structure

Referenced from the main [README](../README.md#project-structure), which only covers the
top-level layout — this file has the full annotated source tree.

```
cmd/
  main.go                              # Operator entry point: manager + PlacementServer
api/v1alpha1/
  orchestrationprofile_types.go        # CRD schema
  zz_generated.deepcopy.go             # Auto-generated — DO NOT EDIT
pkg/
  placement/
    types.go                           # Shared wire types (PlacementContext, DecisionResponse,
                                       # NodeScore) — importable by both operator and scheduler
  datasource/                          # What we read from other tools; never imports internal/
    datasource.go                      # LiveUsage and UsageHistory — a new tool implements one or both
    metrics_server.go                  # LiveUsage from the metrics.k8s.io API
    prometheus.go                      # UsageHistory from a Prometheus (PROMETHEUS_URL)
internal/
  controller/
    orchestrationprofile_controller.go # Main reconciler
    op_index.go                        # O(1) field index (ProfileByAppRefIndex)
    op_watchers.go                     # Pod/Workload → Profile event mapping
    op_validation.go                   # Spec validation
    op_status.go                       # Status computation + event recording
    op_pod_discovery.go                # Pod resolution (OwnerReference walk)
    op_constants.go                    # Status enum + event reason constants
  placement-server/
    server.go                          # PlacementServer HTTP service (:8090)
                                       #   POST /api/v1/placement/filter    (plugin energy gate)
                                       #   POST /api/v1/placement/score     (plugin AI scoring)
                                       #   POST /extender/filter            (extender filter)
                                       #   POST /extender/prioritize        (extender scoring)
    builder.go                         # Assembles DecisionRequest + CheckEnergyGate (incl. EAO profile fetch)
    client.go                          # HTTP client to external AI agent
    types.go                           # Type aliases → pkg/placement (zero churn)
    extender_types.go                  # Kubernetes scheduler extender protocol types
                                       #   ExtenderArgs, ExtenderFilterResult, HostPriorityList,
                                       #   HostPriority, EnergyGateResult
  rebalance/                           # See internal/rebalance/README.md for full details
    reconciler.go                      # Detection stage — hybrid periodic + event-driven triggers
    triggers.go                        # TriggerEvaluator — one ordered list of triggers (see docs/add-a-rule.md)
    pressure.go                        # NodePressureEvaluator — CPU/Memory pressure via metrics-server
    writer.go                          # StateWriter — sole writer of status.rebalancingStatus
    state.go                           # Decision lifecycle state machine transition table
    engine.go                          # manager.Runnable registration
  observability/                       # What the operator publishes about itself (see docs/instrumentation.md)
    metrics/                           # hiro_* Prometheus metrics, one file per subsystem
    tracing/                           # OpenTelemetry traces, off unless OTEL_EXPORTER_OTLP_ENDPOINT is set
  webhook/v1/
    pod_webhook.go                     # PodCustomDefaulter — sets spec.schedulerName on governed pods
                                       # Soft-fail: profile lookup errors allow pod unchanged
  utils/
    helpers.go                         # ResolveAppFromPod, KeysOf, NodeNames
scheduler-plugin/                      # Separate Go module (own go.mod)
  plugin.go                            # HIROScore: FilterPlugin + PreScorePlugin + ScorePlugin
  client.go                            # PlacementClient (HTTP POST to operator)
  client_test.go                       # httptest-based unit tests
  cmd/
    main.go                            # hiro-scheduler binary entry point
  Dockerfile                           # Build context: repo root
  go.mod                               # k8s.io/kubernetes v1.35.0 + staging replace block
  pin_k8s_version.sh                   # Pin go.mod to a specific K8s minor version
ai-decision-service/                   # Separate Go module (own go.mod); decides placement and rebalance
  cmd/
    main.go                            # Reads AI_DECISION_SERVICE_* env, starts the HTTP server
  server/
    config.go                          # Defaults for every setting
    server.go                          # /healthz + the decision endpoint (placement and rebalance)
    server_test.go                     # httptest-based unit tests
  scorer/
    config.go                          # Scorer defaults + Validate
    scorer.go                          # Packed / Balanced / Spread node scoring, one map entry each (see docs/add-a-rule.md)
    scorer_test.go                     # Table tests + benchmark
  model/                               # Decision models, one adapter per API, not per model (see docs/decision-models.md)
    decider.go                         # Placement/RebalanceDecider interfaces + one factory per flow (provider → adapter)
    config.go                          # Model defaults + Validate
    http.go                            # postJSON: the one HTTP call every adapter makes (JSON, API key, status)
    kev_model.go                       # Kev adapter (System One API)
    kev_model.md                       # Kev wiring, how it works, accuracy, gaps, next steps
    openai_model.go                    # openai-compatible adapter: any OpenAI-style LLM, settings only
  Dockerfile                           # Build context: repo root
  go.mod                               # Imports the root module's pkg/placement contract (replace => ../)
config/
  crd/bases/                           # Generated CRDs — DO NOT EDIT
  rbac/                                # Generated RBAC — DO NOT EDIT
  manager/
    manager.yaml                       # Operator Deployment (env vars, ports, resources)
    placement_service_patch.yaml       # ClusterIP Service for PlacementServer (:8090)
  scheduler/
    kustomization.yaml                 # Kustomize base for scheduler manifests
    serviceaccount.yaml                # Scheduler ServiceAccount
    clusterrole.yaml                   # Scheduler RBAC (nodes, pods, bindings, leases…)
    clusterrolebinding.yaml
    configmap.yaml                     # KubeSchedulerConfiguration + HIROScore pluginConfig
    deployment.yaml                    # hiro-scheduler Deployment (2 replicas, HA)
  extender/
    scheduler-config.yaml              # Extender KubeSchedulerConfiguration template
                                       # (urlPrefix uses DNS; deploy_extender.sh substitutes ClusterIP)
  samples/                             # Example OrchestrationProfile + nginx Deployment
  components/
    metrics/                           # Kustomize Component — metrics Service + manager_metrics_patch.yaml
                                       # Shared by config/default and config/default-with-webhook
  default/                             # Kustomize base — operator only, no webhook
  default-with-webhook/                # Kustomize overlay — operator + MutatingWebhook + cert-manager TLS
                                       # Used by make deploy-scheduler; replacements: block derives all
                                       # Certificate dnsNames and MWC CA annotation from resource names
                                       # (no hardcoded values)
  webhook/
    service.yaml                       # Webhook Service (port 443 → 9443)
    manifests.yaml                     # MutatingWebhookConfiguration (failurePolicy: Ignore, CREATE only)
  certmanager/
    certificate-webhook.yaml           # cert-manager Certificate for webhook TLS
    certificate-metrics.yaml           # cert-manager Certificate for metrics TLS
    issuer.yaml                        # Self-signed Issuer
    kustomizeconfig.yaml               # nameReference: Issuer → Certificate.spec.issuerRef
deploy/                                # Everything deployment — see deploy/README.md
  scripts/
    deploy_full_stack_with_helm.sh     # Recommended local path: Kind + umbrella chart [deploy|clean|destroy]
    deploy_full_stack.sh               # Scripted full-stack entry point (phases 1–9) — all parameters defined here
    deploy_operator.sh                 # Operator-only deploy (base or webhook overlay per DEPLOY_SCHEDULER_PLUGIN)
    deploy_scheduler.sh                # Scheduler-only deploy (build → push → kustomize → pull secret → rollout)
    deploy_extender.sh                 # Extender deploy: resolve ClusterIP → ConfigMap → privileged Job → kubelet restart
    undeploy_extender.sh               # Roll back: restore original kube-scheduler manifest
    install_metrics_server.sh          # Idempotent metrics-server installer
    install_prometheus_operator.sh     # Idempotent Prometheus Operator installer
    patch_scheduler_static_pod.py      # Patch Job script: adds --config, hostPath volume, and
                                       # hiro.io/last-updated annotation (triggers kubelet restart)
  manifests/
    mock_decision_agent.yaml           # In-cluster mock AI agent (Deployment + Service + ConfigMap)
    ai_decision_service.yaml           # In-cluster AI Decision Service (Deployment + Service)
  helm/
    hiro-adaptive-platform/            # Umbrella chart: operator (dist/chart subchart) + webhook +
                                       # scheduler plugin/extender + mock agent or AI Decision Service
    prerequisites/                     # helmfile.yaml: cert-manager, metrics-server, kube-prometheus-stack,
                                       # each its own release, plus our values for each
demo/
  lib/demo_common.sh                   # Helpers shared by both demo scripts
  demo_rebalance_with_ai_decision_service.sh  # Selectable scenarios against the real AI Decision Service,
                                       # with PASS/FAIL checks and a full restore after each
  demo_rebalance_with_mock_agent.sh    # Drives the six rebalance lifecycle beats against a running stack
                                       # (needs the mock agent: USE_MOCK_AGENT=true USE_AI_DECISION_SERVICE=false)
hack/
  boilerplate.go.txt                   # License header for controller-gen (make generate)
dist/
  chart/                               # Generated Helm chart — DO NOT EDIT
  install.yaml                         # Generated single-file install bundle
test/e2e/                              # End-to-end tests (Kind)
```

## How this layout was scaffolded

Generated with [Kubebuilder](https://book.kubebuilder.io/):

```bash
kubebuilder init \
  --domain orchestration.hiro.io \
  --repo github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator \
  --owner "HIRO Adaptive Orchestrator"

kubebuilder create api \
  --group orchestration --version v1alpha1 --kind OrchestrationProfile \
  --resource=true --controller=true

kubebuilder edit --plugins=helm/v2-alpha
```

> Do **not** re-run these on an existing checkout — they modify project scaffolding. For
> regenerating against a newer Kubebuilder release, see [upgrading.md](upgrading.md#kubebuilder-version).
