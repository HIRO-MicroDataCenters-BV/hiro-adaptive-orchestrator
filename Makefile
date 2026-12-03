# Image URL to use all building/pushing image targets
IMG ?= controller:latest

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= hiro-adaptive-orchestrator-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

# Every Go module in the repo; golangci-lint stops at a nested go.mod, so each is linted on its own.
GO_MODULES ?= . scheduler-plugin ai-decision-service

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter on every Go module
	@rc=0; for m in $(GO_MODULES); do echo "Linting $$m"; (cd $$m && "$(GOLANGCI_LINT)" run) || rc=1; done; exit $$rc

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter on every Go module and perform fixes
	@rc=0; for m in $(GO_MODULES); do echo "Linting $$m"; (cd $$m && "$(GOLANGCI_LINT)" run --fix) || rc=1; done; exit $$rc

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# Dockerfile's builder stage is already pinned to --platform=$$BUILDPLATFORM,
	# so no Dockerfile.cross copy/sed step is needed here.
	- $(CONTAINER_TOOL) buildx create --name hiro-adaptive-orchestrator-builder
	$(CONTAINER_TOOL) buildx use hiro-adaptive-orchestrator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} .
	- $(CONTAINER_TOOL) buildx rm hiro-adaptive-orchestrator-builder

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: deploy-scheduler
deploy-scheduler: manifests kustomize ## Deploy controller + webhook + cert-manager TLS (DEPLOY_SCHEDULER_PLUGIN=true).
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default-with-webhook | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: undeploy-scheduler
undeploy-scheduler: kustomize ## Undeploy controller + webhook + cert-manager TLS resources deployed via deploy-scheduler. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default-with-webhook | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.9.0
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

##@ Helm Deployment

## Helm binary to use for deploying the chart
HELM ?= helm
## Namespace to deploy the Helm release
HELM_NAMESPACE ?= hiro-adaptive-orchestrator-system
## Name of the Helm release
HELM_RELEASE ?= hiro-adaptive-orchestrator
## Path to the Helm chart directory
HELM_CHART_DIR ?= dist/chart
## Additional arguments to pass to helm commands
HELM_EXTRA_ARGS ?=

.PHONY: install-helm
install-helm: ## Install Helm v4+ (some CI runner images ship an older v3 pre-installed).
	@major=$$($(HELM) version --template '{{.Version}}' 2>/dev/null | sed -E 's/^v([0-9]+).*/\1/'); \
	if [ -z "$$major" ] || [ "$$major" -lt 4 ]; then \
		echo "Installing Helm v4..." && \
		curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-4 | bash; \
	fi

.PHONY: helm-deploy
helm-deploy: install-helm ## Deploy manager to the K8s cluster via Helm. Specify an image with IMG.
	$(HELM) upgrade --install $(HELM_RELEASE) $(HELM_CHART_DIR) \
		--namespace $(HELM_NAMESPACE) \
		--create-namespace \
		--set manager.image.repository=$${IMG%:*} \
		--set manager.image.tag=$${IMG##*:} \
		--wait \
		--timeout 5m \
		$(HELM_EXTRA_ARGS)

.PHONY: helm-uninstall
helm-uninstall: ## Uninstall the Helm release from the K8s cluster.
	$(HELM) uninstall $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-status
helm-status: ## Show Helm release status.
	$(HELM) status $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-history
helm-history: ## Show Helm release history.
	$(HELM) history $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-rollback
helm-rollback: ## Rollback to previous Helm release.
	$(HELM) rollback $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

## Path to the full-stack umbrella Helm chart
HELM_PLATFORM_CHART_DIR ?= deploy/helm/hiro-adaptive-platform
## Name of the full-stack Helm release
HELM_PLATFORM_RELEASE ?= hiro-adaptive-platform

.PHONY: helm-platform-lint
helm-platform-lint: ## Lint the full-stack umbrella chart.
	$(HELM) dependency update $(HELM_PLATFORM_CHART_DIR)
	$(HELM) lint $(HELM_PLATFORM_CHART_DIR)

.PHONY: helm-platform-template
helm-platform-template: ## Render the full-stack umbrella chart (no cluster required).
	$(HELM) dependency update $(HELM_PLATFORM_CHART_DIR)
	$(HELM) template $(HELM_PLATFORM_RELEASE) $(HELM_PLATFORM_CHART_DIR) \
		$(HELM_EXTRA_ARGS)

.PHONY: helm-platform-deploy
helm-platform-deploy: install-helm ## Deploy the full stack via the umbrella Helm chart.
	$(HELM) dependency update $(HELM_PLATFORM_CHART_DIR)
	$(HELM) upgrade --install $(HELM_PLATFORM_RELEASE) $(HELM_PLATFORM_CHART_DIR) \
		--namespace $(HELM_NAMESPACE) \
		--create-namespace \
		--wait \
		--timeout 10m \
		$(HELM_EXTRA_ARGS)

.PHONY: helm-platform-template-check
helm-platform-template-check: ## Regression-check helm lint/template across representative value combinations.
	$(HELM) dependency update $(HELM_PLATFORM_CHART_DIR)
	$(HELM) lint $(HELM_PLATFORM_CHART_DIR)
	@fail=0; \
	run() { \
		echo "--- $$1 ---"; \
		name="$$1"; shift; \
		if $(HELM) template $(HELM_PLATFORM_RELEASE) $(HELM_PLATFORM_CHART_DIR) \
			"$$@" >/dev/null; then \
			echo "PASS: $$name"; \
		else \
			echo "FAIL: $$name"; \
			fail=1; \
		fi; \
	}; \
	run "defaults"; \
	run "webhook + scheduler plugin" \
		--set webhook.enable=true --set scheduler.mode=plugin \
		--set scheduler.plugin.image.tag=v0.1.0; \
	run "scheduler extender" --set scheduler.mode=extender; \
	run "webhook, cert-manager TLS" \
		--set webhook.enable=true --set scheduler.mode=plugin \
		--set scheduler.plugin.image.tag=v0.1.0 --set webhook.tls.mode=certManager; \
	run "single key override" \
		--set hiro-operator.config.REBALANCE_MIN_CPU=100m; \
	run "mock agent" --set mockAgent.enable=true; \
	run "ai decision service" --set aiDecisionService.enable=true; \
	run "all features on" \
		--set webhook.enable=true --set scheduler.mode=plugin \
		--set scheduler.plugin.image.tag=v0.1.0 \
		--set aiDecisionService.enable=true \
		--set hiro-operator.prometheus.enabled=true \
		--set scheduler.plugin.metrics.serviceMonitor.enabled=true; \
	if [ "$$fail" -ne 0 ]; then \
		echo ""; echo "helm-platform-template-check: one or more combinations FAILED (see above)."; \
		exit 1; \
	fi; \
	echo ""; echo "helm-platform-template-check: all combinations passed."

.PHONY: helm-platform-uninstall
helm-platform-uninstall: ## Uninstall the full-stack Helm release.
	$(HELM) uninstall $(HELM_PLATFORM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-platform-status
helm-platform-status: ## Show full-stack Helm release status.
	$(HELM) status $(HELM_PLATFORM_RELEASE) --namespace $(HELM_NAMESPACE)

##@ Scheduler Build
#
# The scheduler lives in scheduler-plugin/ — a separate Go module with its own
# go.mod and go.sum that pins k8s.io/kubernetes to a specific minor version.
# The operator's go.mod is never modified.
#
# To target a different K8s minor version:
#   scheduler-plugin/pin_k8s_version.sh v1.36.0
#   cd scheduler-plugin && go mod tidy
#
# Supported policy: current K8s minor + 2 previous minors.
# Image tag format: $(SCHED_IMG):$(SCHED_VERSION)-k8s$(SCHED_K8S_VERSION)

## Scheduler image registry (without tag)
SCHED_IMG ?= ghcr.io/hiro-microdatacenters-bv/hiro-adaptive-orchestrator/hiro-scheduler
## Project version embedded in the scheduler image tag
SCHED_VERSION ?= v0.1.0
## Target K8s minor version for this scheduler build
SCHED_K8S_VERSION ?= v1.35.0

# Full image tag — encodes both project version and target K8s version
SCHED_IMG_TAG = $(SCHED_IMG):$(SCHED_VERSION)-k8s$(SCHED_K8S_VERSION)

.PHONY: pin-k8s-version
pin-k8s-version: ## Update scheduler-plugin/go.mod for SCHED_K8S_VERSION and tidy.
	scheduler-plugin/pin_k8s_version.sh $(SCHED_K8S_VERSION)
	cd scheduler-plugin && go mod tidy

.PHONY: build-scheduler
build-scheduler: ## Build the HIRO scheduler binary into bin/hiro-scheduler.
	cd scheduler-plugin && go build \
		-ldflags="-X main.k8sVersion=$(SCHED_K8S_VERSION)" \
		-o ../bin/hiro-scheduler \
		./cmd/

.PHONY: test-scheduler
test-scheduler: ## Run tests for the HIRO scheduler.
	cd scheduler-plugin && go test ./... -cover

.PHONY: docker-build-scheduler
docker-build-scheduler: ## Build scheduler Docker image for SCHED_K8S_VERSION (tag: $(SCHED_IMG_TAG)).
	$(CONTAINER_TOOL) build \
		--build-arg K8S_VERSION=$(SCHED_K8S_VERSION) \
		-t $(SCHED_IMG_TAG) \
		-f scheduler-plugin/Dockerfile \
		.

.PHONY: docker-push-scheduler
docker-push-scheduler: ## Push scheduler image $(SCHED_IMG_TAG) to the registry.
	$(CONTAINER_TOOL) push $(SCHED_IMG_TAG)

##@ AI Decision Service Build

## AI Decision Service image registry (without tag)
AI_DS_IMG ?= ghcr.io/hiro-microdatacenters-bv/hiro-adaptive-orchestrator/ai-decision-service
## Project version embedded in the AI Decision Service image tag
AI_DS_VERSION ?= v0.1.0

# Full image tag — encodes both project version
AI_DS_IMG_TAG = $(AI_DS_IMG):$(AI_DS_VERSION)

.PHONY: build-ai-decision-service
build-ai-decision-service: ## Build the AI Decision Service binary into bin/ai-decision-service.
	cd ai-decision-service && go build \
		-o ../bin/ai-decision-service \
		./cmd/

.PHONY: test-ai-decision-service
test-ai-decision-service: ## Run tests for the AI Decision Service.
	cd ai-decision-service && go test ./... -cover

.PHONY: docker-build-ai-decision-service
docker-build-ai-decision-service: ## Build AI Decision Service Docker image (tag: $(AI_DS_IMG_TAG)).
	$(CONTAINER_TOOL) build \
		-t $(AI_DS_IMG_TAG) \
		-f ai-decision-service/Dockerfile \
		.

.PHONY: docker-push-ai-decision-service
docker-push-ai-decision-service: ## Push AI Decision Service image $(AI_DS_IMG_TAG) to the registry.
	$(CONTAINER_TOOL) push $(AI_DS_IMG_TAG)

