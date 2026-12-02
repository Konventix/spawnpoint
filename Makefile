# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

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
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="{./api/...,./cmd/...,./internal/controller/...}" output:crd:artifacts:config=config/crd/bases
	# The api role has its own RBAC markers (internal/api/rbac.go) and its own Role (spec §7).
	"$(CONTROLLER_GEN)" rbac:roleName=spawnpoint-api paths="./internal/api/..." output:rbac:artifacts:config=config/rbac/api
	# The ui role (read-only status page) has its own markers (internal/ui/rbac.go) and Role too.
	"$(CONTROLLER_GEN)" rbac:roleName=spawnpoint-ui paths="./internal/ui/..." output:rbac:artifacts:config=config/rbac/ui
	# ClusterRoles for people, aggregated into the default view/edit/admin roles by the chart
	# (internal/rbac/{view,edit}, docs/deployment.md "RBAC for people").
	"$(CONTROLLER_GEN)" rbac:roleName=spawnpoint-aggregate-view paths="./internal/rbac/view/..." output:rbac:artifacts:config=config/rbac/aggregate/view
	"$(CONTROLLER_GEN)" rbac:roleName=spawnpoint-aggregate-edit paths="./internal/rbac/edit/..." output:rbac:artifacts:config=config/rbac/aggregate/edit
	@$(MAKE) --no-print-directory chart-sync

# The Helm chart carries copies of the generated CRDs and RBAC rules (charts/spawnpoint/files/), so
# it can never drift from the markers: make manifests refreshes them and CI fails on a diff. The
# chart turns the controller's generated ClusterRole rules into a Role in the game namespace
# (gameNamespace), bound to the ServiceAccount in the release namespace.
CHART_DIR ?= charts/spawnpoint
.PHONY: chart-sync
chart-sync: ## Copy the generated CRDs and RBAC rules into the Helm chart (part of make manifests).
	rm -rf $(CHART_DIR)/files/crds && mkdir -p $(CHART_DIR)/files/crds $(CHART_DIR)/files/rbac
	cp config/crd/bases/*.yaml $(CHART_DIR)/files/crds/
	cp config/rbac/role.yaml $(CHART_DIR)/files/rbac/controller-role.yaml
	cp config/rbac/api/role.yaml $(CHART_DIR)/files/rbac/api-role.yaml
	cp config/rbac/ui/role.yaml $(CHART_DIR)/files/rbac/ui-role.yaml
	cp config/rbac/aggregate/view/role.yaml $(CHART_DIR)/files/rbac/aggregate-view-role.yaml
	cp config/rbac/aggregate/edit/role.yaml $(CHART_DIR)/files/rbac/aggregate-edit-role.yaml

# Kubernetes version of the reference cluster, for kubeconform's schemas.
CHART_KUBE_VERSION ?= 1.35.0
CHART_RENDER_DIR ?= $(LOCALBIN)/chart-render
.PHONY: chart-test
chart-test: chart-sync kubeconform ## Lint and render the Helm chart (CI fixture and dev values), validate with kubeconform, run test/chart.
	@rm -rf "$(CHART_RENDER_DIR)" && mkdir -p "$(CHART_RENDER_DIR)"
	@set -e; for f in $(CHART_DIR)/ci/prod-values.yaml $(CHART_DIR)/ci/gateway-values.yaml $(CHART_DIR)/values-dev.yaml; do \
		echo "--- $$f"; \
		$(HELM) lint --strict $(CHART_DIR) -f "$$f"; \
		$(HELM) template spawnpoint $(CHART_DIR) --namespace spawnpoint -f "$$f" > "$(CHART_RENDER_DIR)/$$(basename "$$f")"; \
	done
	@# The upstream schemas have none for CustomResourceDefinition; the CRDs come from controller-gen
	@# and envtest loads them in make test, test/chart compares them with config/crd/bases. The
	@# monitoring objects (VictoriaMetrics operator, grafana-operator) have none either; test/chart
	@# checks their selectors, rule expressions and dashboard JSON. Gateway and HTTPRoute (Gateway API,
	@# ci/gateway-values.yaml) have no upstream schema either; helm lint --strict and the values schema
	@# cover their inputs.
	"$(KUBECONFORM)" -strict -summary -kubernetes-version $(CHART_KUBE_VERSION) \
		-skip CustomResourceDefinition,VMServiceScrape,VMRule,GrafanaDashboard,Gateway,HTTPRoute "$(CHART_RENDER_DIR)"
	@# values.schema.json must reject unknown keys: a typo would otherwise render a default silently.
	@if $(HELM) template spawnpoint $(CHART_DIR) -f $(CHART_DIR)/ci/prod-values.yaml --set api.replcias=3 >/dev/null 2>&1; then \
		echo "values.schema.json accepted an unknown key" >&2; exit 1; fi
	CHART_TEST_REQUIRED=1 HELM=$(HELM) go test -count=1 ./test/chart/

.PHONY: kind-deploy
kind-deploy: manifests kind ## Install the Helm chart into kind (local image, fake OIDC issuer and webhook receiver in the cluster), then smoke it through the in-cluster Service.
	KIND=$(KIND) KUBECTL=$(KUBECTL) HELM=$(HELM) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-deploy.sh

.PHONY: kind-undeploy
kind-undeploy: ## Uninstall the Helm release and the dev helpers of make kind-deploy from kind (CRDs stay).
	KUBECTL=$(KUBECTL) HELM=$(HELM) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-deploy.sh undeploy

.PHONY: kind-ui-smoke
kind-ui-smoke: kind ## Check the status UI of the release from make kind-deploy: pages, summary JSON, security headers, read-only, NetworkPolicy, no Secret values.
	KUBECTL=$(KUBECTL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-ui-smoke.sh

.PHONY: generate
generate: controller-gen generate-api ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: generate-api
generate-api: oapi-codegen ## Generate the API server code (internal/api/gen, internal/api/internalgen) from api/openapi/*.yaml.
	"$(OAPI_CODEGEN)" -config internal/api/gen/oapi-codegen.yaml api/openapi/spawnpoint.yaml
	"$(OAPI_CODEGEN)" -config internal/api/internalgen/oapi-codegen.yaml api/openapi/internal.yaml

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# E2E and local development run only against a kind cluster (spec §16 rule 11). It has its own
# kubeconfig in bin/, so these targets can never reach a real cluster through ~/.kube.
# hack/kind-up.sh installs Agones, snapshot support and storage classes named like the reference cluster.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= spawnpoint-dev
KIND_KUBECONFIG ?= $(LOCALBIN)/kind.kubeconfig
# Every target that talks to a cluster (install, deploy, run, e2e) uses the kind kubeconfig, even if
# KUBECONFIG is set in the environment. Override only deliberately: make deploy KUBECONFIG=...
export KUBECONFIG = $(KIND_KUBECONFIG)

.PHONY: kind-up
kind-up: kind ## Create the local kind cluster with Agones and snapshot support (idempotent).
	KIND=$(KIND) KUBECTL=$(KUBECTL) HELM=$(HELM) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-up.sh

.PHONY: kind-smoke
kind-smoke: ## Check snapshot clone + Agones GameServer on the kind cluster.
	KUBECTL=$(KUBECTL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-smoke.sh

.PHONY: kind-build-smoke
kind-build-smoke: manifests kind ## Run the controller locally against kind and take a fake GameBuild from Pending to Verified.
	KIND=$(KIND) KUBECTL=$(KUBECTL) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-build-smoke.sh

.PHONY: kind-template-smoke
kind-template-smoke: manifests kind ## Run the controller locally against kind: Verified build -> Fleet -> GameServer Ready with MetalLB IP -> next build rolls the Fleet.
	KIND=$(KIND) KUBECTL=$(KUBECTL) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-template-smoke.sh

.PHONY: kind-lease-smoke
kind-lease-smoke: manifests kind ## Run the controller locally against kind: ServerLease via GameServerAllocation -> Ready with endpoint and RCON credentials, renew, release, expiry.
	KIND=$(KIND) KUBECTL=$(KUBECTL) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-lease-smoke.sh

.PHONY: kind-api-smoke
kind-api-smoke: manifests kind ## Run controller and api locally against kind with a fake OIDC issuer and webhook receiver: REST lease -> lease.ready webhook -> credentials -> renew -> release -> lease.released, SSE.
	KIND=$(KIND) KUBECTL=$(KUBECTL) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-api-smoke.sh

.PHONY: kind-token-smoke
kind-token-smoke: manifests kind ## Controller locally with a fake Steam API, api role in kind: token pool -> token-claim -> GameServer Ready with its own GSLT -> release.
	KIND=$(KIND) KUBECTL=$(KUBECTL) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND_CLUSTER=$(KIND_CLUSTER) KIND_KUBECONFIG=$(KIND_KUBECONFIG) ./hack/kind-token-smoke.sh

.PHONY: kind-down
kind-down: kind ## Delete the local kind cluster.
	$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: setup-test-e2e
setup-test-e2e: kind-up ## Set up the kind cluster for e2e tests if it does not exist

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v

.PHONY: cleanup-test-e2e
cleanup-test-e2e: kind-down ## Tear down the kind cluster used for e2e tests

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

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
# Override BASE_IMAGE to build from another registry, e.g.
# make docker-build IMG=<img> BASE_IMAGE=docker.io/library/golang:1.26
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) -t ${IMG} .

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
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name spawnpoint-builder
	$(CONTAINER_TOOL) buildx use spawnpoint-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm spawnpoint-builder
	rm Dockerfile.cross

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
install: manifests kustomize ## Install CRDs into the K8s cluster from KUBECONFIG (default: the kind cluster).
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster from KUBECONFIG (default: the kind cluster). Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster from KUBECONFIG (default: the kind cluster).
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster from KUBECONFIG (default: the kind cluster). Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= $(LOCALBIN)/kind
KUBEBUILDER ?= $(LOCALBIN)/kubebuilder
HELM ?= helm
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
OAPI_CODEGEN ?= $(LOCALBIN)/oapi-codegen
KUBECONFORM ?= $(LOCALBIN)/kubeconform

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries.
# Pinned to the reference cluster minor version (1.35.7) instead of the k8s.io/api version from go.mod.
ENVTEST_K8S_VERSION ?= 1.35

GOLANGCI_LINT_VERSION ?= v2.13.1
OAPI_CODEGEN_VERSION ?= v2.8.0
KIND_VERSION ?= v0.33.0
KUBEBUILDER_VERSION ?= v4.16.0
KUBECONFORM_VERSION ?= v0.7.0

.PHONY: kubebuilder
kubebuilder: $(KUBEBUILDER) ## Download the kubebuilder CLI locally if necessary.
$(KUBEBUILDER): $(LOCALBIN)
	@[ -f "$(KUBEBUILDER)-$(KUBEBUILDER_VERSION)" ] || { \
		echo "Downloading kubebuilder $(KUBEBUILDER_VERSION)"; \
		curl -sSLfo "$(KUBEBUILDER)-$(KUBEBUILDER_VERSION)" \
			"https://github.com/kubernetes-sigs/kubebuilder/releases/download/$(KUBEBUILDER_VERSION)/kubebuilder_$$(go env GOOS)_$$(go env GOARCH)"; \
		chmod +x "$(KUBEBUILDER)-$(KUBEBUILDER_VERSION)"; \
	}
	@ln -sf "$$(realpath "$(KUBEBUILDER)-$(KUBEBUILDER_VERSION)")" "$(KUBEBUILDER)"

.PHONY: kind
kind: $(KIND) ## Download kind locally if necessary.
$(KIND): $(LOCALBIN)
	$(call go-install-tool,$(KIND),sigs.k8s.io/kind,$(KIND_VERSION))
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

.PHONY: oapi-codegen
oapi-codegen: $(OAPI_CODEGEN) ## Download oapi-codegen locally if necessary.
$(OAPI_CODEGEN): $(LOCALBIN)
	$(call go-install-tool,$(OAPI_CODEGEN),github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen,$(OAPI_CODEGEN_VERSION))

.PHONY: kubeconform
kubeconform: $(KUBECONFORM) ## Download kubeconform locally if necessary.
$(KUBECONFORM): $(LOCALBIN)
	$(call go-install-tool,$(KUBECONFORM),github.com/yannh/kubeconform/cmd/kubeconform,$(KUBECONFORM_VERSION))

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
