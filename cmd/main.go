/*
Copyright 2026 HIRO Adaptive Orchestrator.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	metricsclientset "k8s.io/metrics/pkg/client/clientset/versioned"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/controller"
	hirometrics "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/observability/metrics"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/observability/tracing"
	placementserver "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/placement-server"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/rebalance"
	webhookv1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/webhook/v1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/datasource"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// version is injected at build time via -ldflags="-X main.version=vX.Y.Z" and
// reported as service.version on traces.
var version = "unknown"

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(orchestrationv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// parseDurationEnv returns 0 (letting the caller apply its own default) when
// name is unset, or the parsed duration otherwise. Exits the process on an
// invalid value — a misconfigured duration should fail fast at startup, not
// silently fall back to a default the deployer didn't ask for.
func parseDurationEnv(name string) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		setupLog.Error(err, "invalid duration environment variable", "name", name, "value", v)
		os.Exit(1)
	}
	return d
}

// parseFloatEnv is parseDurationEnv's float64 counterpart.
func parseFloatEnv(name string) float64 {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		setupLog.Error(err, "invalid float environment variable", "name", name, "value", v)
		os.Exit(1)
	}
	return f
}

// parseIntEnv is parseDurationEnv's int counterpart.
func parseIntEnv(name string) int {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		setupLog.Error(err, "invalid integer environment variable", "name", name, "value", v)
		os.Exit(1)
	}
	return n
}

// parseQuantityEnv is parseDurationEnv's resource.Quantity counterpart
// (e.g. "500m", "512Mi").
func parseQuantityEnv(name string) resource.Quantity {
	v := os.Getenv(name)
	if v == "" {
		return resource.Quantity{}
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		setupLog.Error(err, "invalid resource.Quantity environment variable", "name", name, "value", v)
		os.Exit(1)
	}
	return q
}

// parseListEnv returns nil (letting the caller apply its own default) when name is
// unset, or its comma-separated items, trimmed, with empty ones dropped.
func parseListEnv(name string) []string {
	var items []string
	for item := range strings.SplitSeq(os.Getenv(name), ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	// Never read: the Helm chart sets it to a hash of the operator config so a
	// config change alters the pod spec and rolls the Deployment.
	flag.String("config-checksum", "", "Ignored; changes when the Helm-rendered operator config changes.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		Port:    webhookPort,
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	restConfig := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "97efdfc7.orchestration.hiro.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// -------------------------------------------------------------------------
	// Register ProfileByAppRefIndex BEFORE SetupWithManager and mgr.Start().
	//
	// This field index enables O(1) profile lookups in:
	//   - internal/controller/op_watchers.go  (pod/workload → profile mapping)
	//   - internal/placement-server/builder.go (pod → governing profile lookup)
	//
	// IMPORTANT: must be registered before the cache starts (before mgr.Start).
	// Registering after cache start will panic.
	// -------------------------------------------------------------------------
	if err := controller.RegisterProfileIndexes(mgr); err != nil {
		setupLog.Error(err, "unable to register profile indexes")
		os.Exit(1)
	}
	if err := placementserver.RegisterPodIndexes(mgr); err != nil {
		setupLog.Error(err, "unable to register pod indexes")
		os.Exit(1)
	}

	if err := (&controller.OrchestrationProfileReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorderFor("orchestrationprofile-controller"), //nolint:staticcheck
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "OrchestrationProfile")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	// -------------------------------------------------------------------------
	// Decision Layer — PlacementServer
	//
	// HTTP server that receives PlacementContext from the kube-scheduler
	// custom scoring plugin and returns NodeScores.
	//
	// Environment variables:
	//   DECISION_AGENT_URL      — base URL of the External AI Agent (required)
	//                             e.g. "http://ai-agent.hiro-system.svc:8080"
	//   DECISION_AGENT_PATH     — HTTP path on the AI agent (optional)
	//                             default: "/api/v1/agent/placement/decision"
	//   DECISION_AGENT_TIMEOUT  — limit on each placement call; rebalance uses REBALANCE_DECISION_TIMEOUT (optional)
	//                             default: "8s"; must be < PLACEMENT_SERVER_REQUEST_TIMEOUT
	//   PLACEMENT_SERVER_PORT   — listening address (optional, default ":8090")
	//   PLACEMENT_SERVER_REQUEST_TIMEOUT — limit on one placement request (optional)
	//                                      default: "10s"
	//   PLACEMENT_SCORE_PATH         — HTTP path for AI scoring (optional)
	//                                  default: "/api/v1/placement/score"
	//   PLACEMENT_FILTER_PATH        — HTTP path for energy gate filter (optional)
	//                                  default: "/api/v1/placement/filter"
	//   PLACEMENT_SERVER_HEALTH_PATH — HTTP path for health probes (optional)
	//                                  default: "/healthz"
	//   EAO_GROUP               — API group of EnergyAwareOrchestration CRD
	//                             (optional, default "eas.hiro.io")
	//   EAO_VERSION             — API version of EnergyAwareOrchestration CRD
	//                             (optional, default "v1")
	//   EAO_KIND                — Kind of EnergyAwareOrchestration CRD
	//                             (optional, default "EnergyAwareOrchestration")
	//   PROMETHEUS_URL          — Prometheus for each container's usage over a window in
	//                             rebalance requests (optional, empty leaves it off)
	//   REBALANCE_USAGE_WINDOW  — span of that usage and of the OOM kills counted (optional, default "24h")
	//   REBALANCE_RECENT_USAGE_WINDOW — span of each container's recent average cpu use (optional, default "10m")
	//   PROMETHEUS_TIMEOUT      — limit on all usage queries of one request (optional, default "3s")
	// -------------------------------------------------------------------------
	decisionAgentURL := os.Getenv("DECISION_AGENT_URL")
	if decisionAgentURL == "" {
		setupLog.Error(nil, "DECISION_AGENT_URL environment variable is required")
		os.Exit(1)
	}

	decisionAgentPath := os.Getenv("DECISION_AGENT_PATH")
	if decisionAgentPath == "" {
		decisionAgentPath = "/api/v1/agent/placement/decision"
	}

	placementServerPort := os.Getenv("PLACEMENT_SERVER_PORT")
	if placementServerPort == "" {
		placementServerPort = ":8090"
	}

	placementScorePath := os.Getenv("PLACEMENT_SCORE_PATH")
	if placementScorePath == "" {
		placementScorePath = "/api/v1/placement/score"
	}

	placementFilterPath := os.Getenv("PLACEMENT_FILTER_PATH")
	if placementFilterPath == "" {
		placementFilterPath = "/api/v1/placement/filter"
	}

	placementServerHealthPath := os.Getenv("PLACEMENT_SERVER_HEALTH_PATH")
	if placementServerHealthPath == "" {
		placementServerHealthPath = "/healthz"
	}

	extenderFilterPath := os.Getenv("EXTENDER_FILTER_PATH")
	if extenderFilterPath == "" {
		extenderFilterPath = "/extender/filter"
	}

	extenderPrioritizePath := os.Getenv("EXTENDER_PRIORITIZE_PATH")
	if extenderPrioritizePath == "" {
		extenderPrioritizePath = "/extender/prioritize"
	}

	decisionAgentTimeout := parseDurationEnv("DECISION_AGENT_TIMEOUT")
	if decisionAgentTimeout <= 0 {
		decisionAgentTimeout = placementserver.DefaultDecisionAgentTimeout
	}
	placementServerRequestTimeout := parseDurationEnv("PLACEMENT_SERVER_REQUEST_TIMEOUT")
	if placementServerRequestTimeout <= 0 {
		placementServerRequestTimeout = placementserver.DefaultRequestTimeout
	}
	// The request's limit also covers building the AI request, so the agent call must end sooner.
	if decisionAgentTimeout >= placementServerRequestTimeout {
		setupLog.Error(nil, "DECISION_AGENT_TIMEOUT must be less than PLACEMENT_SERVER_REQUEST_TIMEOUT",
			"decisionAgentTimeout", decisionAgentTimeout,
			"placementServerRequestTimeout", placementServerRequestTimeout)
		os.Exit(1)
	}

	eaoGroup := os.Getenv("EAO_GROUP")
	if eaoGroup == "" {
		eaoGroup = "eas.hiro.io"
	}
	eaoVersion := os.Getenv("EAO_VERSION")
	if eaoVersion == "" {
		eaoVersion = "v1"
	}
	eaoKind := os.Getenv("EAO_KIND")
	if eaoKind == "" {
		eaoKind = "EnergyAwareOrchestration"
	}
	eaoGVK := schema.GroupVersionKind{
		Group:   eaoGroup,
		Version: eaoVersion,
		Kind:    eaoKind + "List",
	}
	setupLog.Info("decision layer configured",
		"agentURL", decisionAgentURL,
		"agentPath", decisionAgentPath,
		"agentTimeout", decisionAgentTimeout,
		"placementRequestTimeout", placementServerRequestTimeout,
		"placementScorePath", placementScorePath,
		"placementFilterPath", placementFilterPath,
		"placementHealthPath", placementServerHealthPath,
		"extenderFilterPath", extenderFilterPath,
		"extenderPrioritizePath", extenderPrioritizePath,
		"eaoGroup", eaoGVK.Group,
		"eaoVersion", eaoGVK.Version,
		"eaoKind", eaoGVK.Kind,
	)

	enableWebhooks := os.Getenv("ENABLE_WEBHOOKS") != "false"
	hiroSchedulerName := os.Getenv("HIRO_SCHEDULER_NAME")
	if hiroSchedulerName == "" {
		hiroSchedulerName = webhookv1.DefaultSchedulerName
	}
	setupLog.Info("webhook configured",
		"enableWebhooks", enableWebhooks,
		"schedulerName", hiroSchedulerName,
	)

	// How to find an app's EAO, and which decision.action values mean run now and which mean hold.
	eaoSettings := placementserver.NewEAOSettings(eaoGVK)
	if v := parseListEnv("EAO_RUN_NOW_ACTIONS"); v != nil {
		eaoSettings.VerdictConfig.RunNowActions = v
	}
	if v := parseListEnv("EAO_HOLD_ACTIONS"); v != nil {
		eaoSettings.VerdictConfig.HoldActions = v
	}
	if err := eaoSettings.VerdictConfig.Validate(); err != nil {
		setupLog.Error(err, "invalid EAO action mapping")
		os.Exit(1)
	}
	setupLog.Info("EAO action mapping configured",
		"runNow", eaoSettings.VerdictConfig.RunNowActions, "hold", eaoSettings.VerdictConfig.HoldActions)

	// liveUsage is metrics-server (metrics.k8s.io), for the CPUThreshold/MemoryThreshold
	// trigger conditions and the live usage in each decision request. It's an optional
	// cluster component — both soft-fail when it's unavailable, so this client is safe
	// to construct unconditionally.
	metricsClient, err := metricsclientset.NewForConfig(restConfig)
	if err != nil {
		setupLog.Error(err, "unable to create metrics-server client")
		os.Exit(1)
	}
	liveUsage := datasource.MetricsServer{Client: metricsClient}

	// usageHistory adds each container's usage over a window to rebalance requests, from Prometheus.
	// An empty PROMETHEUS_URL leaves it off; the window also bounds which OOM kills count.
	usageWindow := parseDurationEnv("REBALANCE_USAGE_WINDOW")
	if usageWindow <= 0 {
		usageWindow = placementserver.DefaultUsageWindow
	}
	recentUsageWindow := parseDurationEnv("REBALANCE_RECENT_USAGE_WINDOW")
	if recentUsageWindow <= 0 {
		recentUsageWindow = placementserver.DefaultRecentUsageWindow
	}
	prometheusTimeout := parseDurationEnv("PROMETHEUS_TIMEOUT")
	if prometheusTimeout <= 0 {
		prometheusTimeout = datasource.DefaultPrometheusTimeout
	}
	prometheusURL := os.Getenv("PROMETHEUS_URL")
	var usageHistory datasource.UsageHistory
	if prometheusURL != "" {
		usageHistory, err = datasource.NewPrometheus(prometheusURL, prometheusTimeout)
		if err != nil {
			setupLog.Error(err, "invalid PROMETHEUS_URL")
			os.Exit(1)
		}
	}
	setupLog.Info("Rebalance usage history configured",
		"prometheusURL", prometheusURL, "window", usageWindow, "recentWindow", recentUsageWindow,
		"timeout", prometheusTimeout)

	contextBuilder := placementserver.NewDecisionContextBuilder(
		mgr.GetClient(),
		controller.ProfileByAppRefIndex,
		eaoSettings,
		liveUsage,
		usageHistory,
		usageWindow,
		recentUsageWindow,
	)

	// Register the pod scheduler MutatingAdmissionWebhook.
	// Sets spec.schedulerName automatically on pods governed by an OrchestrationProfile,
	// removing the need for users to set it manually in their pod specs.
	// Controlled by ENABLE_WEBHOOKS (default "false" in manager.yaml;
	// set to "true" by deploy/scripts/deploy_full_stack.sh or the Helm chart in plugin mode).
	if enableWebhooks {
		if err := webhookv1.SetupPodWebhookWithManager(mgr, contextBuilder, hiroSchedulerName); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "Pod")
			os.Exit(1)
		}
	}

	// Create the DecisionClient with the External AI Agent URL and path.
	// The client will be used by the PlacementServer to send placement decision requests to the AI agent.
	decisionClient := placementserver.NewDecisionClient(
		decisionAgentURL,
		decisionAgentPath,
		decisionAgentTimeout,
	)

	// -------------------------------------------------------------------------
	// Rebalance Engine
	//
	// Runtime loop that acts on the AI's guidance after initial placement:
	// Watching -> Triggered -> Evaluating -> Decided -> Enacting, always
	// returning to Watching with the cycle's outcome (Enacted/NoOp/Rejected/
	// Deferred/Failed) recorded in history. Registered as a
	// manager.Runnable so its lifecycle matches every other component here.
	//
	// StateWriter is the only component permitted to mutate
	// status.rebalancingStatus — see internal/rebalance/writer.go.
	//
	// Environment variables (all optional; unset/0 uses the package default):
	//   REBALANCE_HISTORY_WINDOW           — how far back status history is kept, e.g. "1h"
	//   REBALANCE_HISTORY_MAX_ENTRIES      — max history entries kept per profile, e.g. "20"
	//   REBALANCE_HISTORY_MESSAGE_MAX      — max characters of a history entry's message, e.g. "200"
	//   REBALANCE_DETECTION_INTERVAL       — periodic detection tick, e.g. "30s"
	//   REBALANCE_DECISION_TIMEOUT         — AI consultation timeout, sized for the largest app, e.g. "60s"
	//   REBALANCE_NODE_PRESSURE_THRESHOLD  — CPU/Memory pressure fraction, e.g. "0.90"
	//   REBALANCE_IMPROVEMENT_THRESHOLD    — minimum Move improvement score to enact, e.g. "20"
	//   REBALANCE_DECISION_STORE_TTL       — how long a Move decision biases scoring, e.g. "60s"
	//   REBALANCE_MOVE_ACTION_TIMEOUT      — max wait for a Move's replacement pod, e.g. "60s"
	//   REBALANCE_MOVE_RATE_LIMIT          — cluster-wide Moves/minute across every profile, e.g. "5"
	//   REBALANCE_SCALE_ACTION_TIMEOUT     — max wait for an AdjustReplicas rollout, e.g. "60s"
	//   REBALANCE_MIN_REPLICAS             — fallback min replicas when no HPA exists, e.g. "1"
	//   REBALANCE_MAX_REPLICAS             — fallback max replicas when no HPA exists, e.g. "10"
	//   REBALANCE_RESOURCE_ACTION_TIMEOUT  — max time spent attempting in-place resize, e.g. "60s"
	//   REBALANCE_MIN_CPU                  — AdjustResources guardrail lower bound, e.g. "50m"
	//   REBALANCE_MAX_CPU                  — AdjustResources guardrail upper bound, e.g. "2"
	//   REBALANCE_MIN_MEMORY               — AdjustResources guardrail lower bound, e.g. "64Mi"
	//   REBALANCE_MAX_MEMORY               — AdjustResources guardrail upper bound, e.g. "2Gi"
	//   REBALANCE_WATCHDOG_STALE_THRESHOLD — max time stuck mid-cycle before force-recovery, e.g. "15m"
	//   REBALANCE_MIN_PENDING_POD_AGE      — how long a pod must exist before an energy retry, e.g. "10s"
	// -------------------------------------------------------------------------
	// Unset/0 fields fall back to the rebalance.DefaultHistory* values.
	rebalanceHistory := rebalance.HistoryConfig{
		Window:     parseDurationEnv("REBALANCE_HISTORY_WINDOW"),
		MaxEntries: parseIntEnv("REBALANCE_HISTORY_MAX_ENTRIES"),
		MessageMax: parseIntEnv("REBALANCE_HISTORY_MESSAGE_MAX"),
	}.WithDefaults()
	rebalanceDetectionInterval := parseDurationEnv("REBALANCE_DETECTION_INTERVAL")
	if rebalanceDetectionInterval <= 0 {
		rebalanceDetectionInterval = rebalance.DefaultDetectionInterval
	}
	rebalanceDecisionTimeout := parseDurationEnv("REBALANCE_DECISION_TIMEOUT")
	if rebalanceDecisionTimeout <= 0 {
		rebalanceDecisionTimeout = rebalance.DefaultDecisionTimeout
	}
	rebalanceNodePressureThreshold := parseFloatEnv("REBALANCE_NODE_PRESSURE_THRESHOLD")
	if rebalanceNodePressureThreshold <= 0 {
		rebalanceNodePressureThreshold = rebalance.DefaultNodePressureThreshold
	}
	rebalanceImprovementThreshold := parseFloatEnv("REBALANCE_IMPROVEMENT_THRESHOLD")
	if rebalanceImprovementThreshold <= 0 {
		rebalanceImprovementThreshold = rebalance.DefaultImprovementThreshold
	}
	rebalanceDecisionStoreTTL := parseDurationEnv("REBALANCE_DECISION_STORE_TTL")
	if rebalanceDecisionStoreTTL <= 0 {
		rebalanceDecisionStoreTTL = placementserver.DefaultDecisionStoreTTL
	}
	rebalanceMoveActionTimeout := parseDurationEnv("REBALANCE_MOVE_ACTION_TIMEOUT")
	if rebalanceMoveActionTimeout <= 0 {
		rebalanceMoveActionTimeout = rebalance.DefaultMoveActionTimeout
	}
	rebalanceMoveRateLimit := parseIntEnv("REBALANCE_MOVE_RATE_LIMIT")
	if rebalanceMoveRateLimit <= 0 {
		rebalanceMoveRateLimit = rebalance.DefaultMoveRateLimit
	}
	rebalanceScaleActionTimeout := parseDurationEnv("REBALANCE_SCALE_ACTION_TIMEOUT")
	if rebalanceScaleActionTimeout <= 0 {
		rebalanceScaleActionTimeout = rebalance.DefaultScaleActionTimeout
	}
	rebalanceMinReplicas := int32(parseIntEnv("REBALANCE_MIN_REPLICAS"))
	if rebalanceMinReplicas <= 0 {
		rebalanceMinReplicas = rebalance.DefaultMinReplicas
	}
	rebalanceMaxReplicas := int32(parseIntEnv("REBALANCE_MAX_REPLICAS"))
	if rebalanceMaxReplicas <= 0 {
		rebalanceMaxReplicas = rebalance.DefaultMaxReplicas
	}
	rebalanceResourceActionTimeout := parseDurationEnv("REBALANCE_RESOURCE_ACTION_TIMEOUT")
	if rebalanceResourceActionTimeout <= 0 {
		rebalanceResourceActionTimeout = rebalance.DefaultResourceActionTimeout
	}
	rebalanceMinCPU := parseQuantityEnv("REBALANCE_MIN_CPU")
	if rebalanceMinCPU.IsZero() {
		rebalanceMinCPU = rebalance.DefaultMinCPU
	}
	rebalanceMaxCPU := parseQuantityEnv("REBALANCE_MAX_CPU")
	if rebalanceMaxCPU.IsZero() {
		rebalanceMaxCPU = rebalance.DefaultMaxCPU
	}
	rebalanceMinMemory := parseQuantityEnv("REBALANCE_MIN_MEMORY")
	if rebalanceMinMemory.IsZero() {
		rebalanceMinMemory = rebalance.DefaultMinMemory
	}
	rebalanceMaxMemory := parseQuantityEnv("REBALANCE_MAX_MEMORY")
	if rebalanceMaxMemory.IsZero() {
		rebalanceMaxMemory = rebalance.DefaultMaxMemory
	}
	rebalanceWatchdogStaleThreshold := parseDurationEnv("REBALANCE_WATCHDOG_STALE_THRESHOLD")
	if rebalanceWatchdogStaleThreshold <= 0 {
		rebalanceWatchdogStaleThreshold = rebalance.DefaultWatchdogStaleThreshold
	}
	rebalanceMinPendingPodAge := parseDurationEnv("REBALANCE_MIN_PENDING_POD_AGE")
	if rebalanceMinPendingPodAge <= 0 {
		rebalanceMinPendingPodAge = rebalance.DefaultMinPendingPodAge
	}
	// Resolved above (not left at the parseXEnv zero-sentinel) so this log
	// line — and everything downstream — reflects what's actually in
	// effect, not "0" for anything the deployer left unset.
	setupLog.Info("rebalance engine configured",
		"historyWindow", rebalanceHistory.Window,
		"historyMaxEntries", rebalanceHistory.MaxEntries,
		"historyMessageMax", rebalanceHistory.MessageMax,
		"detectionInterval", rebalanceDetectionInterval,
		"decisionTimeout", rebalanceDecisionTimeout,
		"nodePressureThreshold", rebalanceNodePressureThreshold,
		"improvementThreshold", rebalanceImprovementThreshold,
		"decisionStoreTTL", rebalanceDecisionStoreTTL,
		"moveActionTimeout", rebalanceMoveActionTimeout,
		"moveRateLimit", rebalanceMoveRateLimit,
		"scaleActionTimeout", rebalanceScaleActionTimeout,
		"minReplicas", rebalanceMinReplicas,
		"maxReplicas", rebalanceMaxReplicas,
		"resourceActionTimeout", rebalanceResourceActionTimeout,
		"minCPU", rebalanceMinCPU.String(),
		"maxCPU", rebalanceMaxCPU.String(),
		"minMemory", rebalanceMinMemory.String(),
		"maxMemory", rebalanceMaxMemory.String(),
		"watchdogStaleThreshold", rebalanceWatchdogStaleThreshold,
		"minPendingPodAge", rebalanceMinPendingPodAge,
	)

	// decisionStore is shared between the PlacementServer (reads it in
	// score, in-process) and the rebalance engine's Move enactor (writes to
	// it before eviction) — both live in this same operator binary.
	decisionStore := placementserver.NewDecisionStore(rebalanceDecisionStoreTTL)

	rebalanceWriter := rebalance.NewStateWriter(
		mgr.GetClient(),
		mgr.GetAPIReader(), // uncached — see NewStateWriter's doc comment on why
		mgr.GetEventRecorderFor("rebalance-engine"), //nolint:staticcheck
		rebalanceHistory,
	)
	rebalanceEngine := rebalance.NewEngine(mgr.GetClient(), rebalanceWriter)
	if err := mgr.Add(rebalanceEngine); err != nil {
		setupLog.Error(err, "unable to register rebalance engine")
		os.Exit(1)
	}

	pressureEvaluator := rebalance.NewNodePressureEvaluator(mgr.GetClient(), liveUsage, rebalanceNodePressureThreshold)
	triggerEvaluator := rebalance.NewTriggerEvaluator(
		mgr.GetClient(), eaoSettings, pressureEvaluator, rebalanceMinPendingPodAge,
	)

	rebalanceDetector := rebalance.NewReconciler(
		mgr.GetClient(),
		rebalanceWriter,
		triggerEvaluator,
		controller.ProfileByAppRefIndex,
		rebalanceDetectionInterval,
		contextBuilder,
		decisionClient,
		rebalanceDecisionTimeout,
		rebalanceImprovementThreshold,
		decisionStore,
		rebalanceMoveActionTimeout,
		rebalanceMoveRateLimit,
		rebalanceScaleActionTimeout,
		rebalanceMinReplicas,
		rebalanceMaxReplicas,
		rebalanceResourceActionTimeout,
		rebalanceMinCPU,
		rebalanceMaxCPU,
		rebalanceMinMemory,
		rebalanceMaxMemory,
		rebalanceWatchdogStaleThreshold,
	)
	// eaoGVK above is the List kind (used for List() calls); Watches()/
	// RESTMapper need the singular item kind, derived here rather than
	// carrying a second GVK variable through main.go.
	eaoItemGVK := eaoGVK
	eaoItemGVK.Kind = strings.TrimSuffix(eaoGVK.Kind, "List")
	if err := rebalanceDetector.SetupWithManager(mgr, eaoItemGVK); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "RebalanceDetection")
		os.Exit(1)
	}
	crmetrics.Registry.MustRegister(hirometrics.NewRebalanceStateGaugeCollector(mgr.GetClient()))

	// Create the PlacementServer with the context builder and decision client.
	// The server will use these to handle incoming placement decision requests from the kube-scheduler plugin.
	placementServer := placementserver.NewPlacementServer(
		contextBuilder,
		decisionClient,
		decisionStore,
		placementServerPort,
		placementScorePath,
		placementFilterPath,
		placementServerHealthPath,
		extenderFilterPath,
		extenderPrioritizePath,
		placementServerRequestTimeout,
	)

	// Start PlacementServer alongside the manager.
	// Shuts down gracefully when the manager context is cancelled.
	ctx := ctrl.SetupSignalHandler()

	// No-op unless OTEL_EXPORTER_OTLP_ENDPOINT is set.
	shutdownTracing, err := tracing.Init(ctx, version)
	if err != nil {
		setupLog.Error(err, "Failed to initialize tracing; continuing without it")
	}
	if shutdownTracing != nil {
		defer func() {
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := shutdownTracing(flushCtx); err != nil {
				setupLog.Error(err, "Failed to flush traces on shutdown")
			}
		}()
	}

	go func() {
		setupLog.Info("starting placement decision server", "addr", placementServer.Addr)
		if err := placementServer.Start(ctx); err != nil {
			setupLog.Error(err, "placement decision server stopped unexpectedly")
			os.Exit(1)
		}
	}()

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	// -------------------------------------------------------------------------
	// Start the manager — blocks until context cancelled.
	// Starts: informer cache, reconciler, leader election, health probes.
	// -------------------------------------------------------------------------
	setupLog.Info("Starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
