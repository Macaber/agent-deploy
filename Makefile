export GOWORK ?= off

# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell GOWORK=$(GOWORK) go env GOBIN))
GOBIN=$(shell GOWORK=$(GOWORK) go env GOPATH)/bin
else
GOBIN=$(shell GOWORK=$(GOWORK) go env GOBIN)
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

.PHONY: portal
portal: ## Build the embedded Portal UI (requires Node.js 20.19+).
	cd web/portal && npm ci --no-audit --no-fund && npm run build

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: check
check: fmt vet test ## Run formatting, static checks, and all unit/invariant tests.

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= agent-deploy-test-e2e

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

.PHONY: check
check: fmt vet test ## Run formatting, static checks, and all unit/invariant tests.

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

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

.PHONY: workspace-gateway-cleanup
workspace-gateway-cleanup: ## Build the migration/rollback CLI.
	go build -buildvcs=false -o bin/workspace-gateway-cleanup ./cmd/workspace-gateway-cleanup

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
API_IMG ?= api-server:latest
API_PLATFORM ?= linux/amd64

.PHONY: docker-build-api-server
docker-build-api-server: ## Build the api-server image (embeds the committed portal.html).
	$(CONTAINER_TOOL) build --platform $(API_PLATFORM) -f Dockerfile.api-server -t $(API_IMG) .

MIGRATE_IMG ?= migrate-server:latest
MIGRATE_PLATFORM ?= linux/amd64

.PHONY: docker-build-migrate-server
docker-build-migrate-server: ## Build the migrate-server image (DaemonSet; embeds portal.html, bundles ossutil).
	$(CONTAINER_TOOL) build --platform $(MIGRATE_PLATFORM) -f Dockerfile.migrate-server -t $(MIGRATE_IMG) .

OSS_MIGRATE_IMG ?= oss-migrate-server:latest
OSS_MIGRATE_PLATFORM ?= linux/amd64

.PHONY: docker-build-oss-migrate-server
docker-build-oss-migrate-server: ## Build the oss-migrate-server image (Deployment; OSS to OSS data migration, embeds portal.html, bundles ossutil).
	$(CONTAINER_TOOL) build --platform $(OSS_MIGRATE_PLATFORM) -f Dockerfile.oss-migrate-server -t $(OSS_MIGRATE_IMG) .

GATEWAY_IMG ?= workspace-gateway:latest
GATEWAY_PLATFORM ?= linux/amd64

.PHONY: docker-build-workspace-gateway
docker-build-workspace-gateway: ## Build the unified workspace-gateway image.
	$(CONTAINER_TOOL) build --platform $(GATEWAY_PLATFORM) -f Dockerfile.workspace-gateway -t $(GATEWAY_IMG) .

OSS_WATCHDOG_IMG ?= oss-watchdog:latest
OSS_WATCHDOG_PLATFORM ?= linux/amd64

.PHONY: docker-build-oss-watchdog
docker-build-oss-watchdog: ## Build the oss-watchdog image.
	$(CONTAINER_TOOL) build --platform $(OSS_WATCHDOG_PLATFORM) -f Dockerfile.oss-watchdog -t $(OSS_WATCHDOG_IMG) .

##@ Build & save images (docker build --platform + docker save to deploy/)

# Shared knobs for the convenience targets below.
#   make workspace-operator VERSION=v1.0.7
# builds <name>:<VERSION> for linux/amd64 and saves it to deploy/<name>.tar
VERSION ?= latest
PLATFORM ?= linux/amd64
IMAGE_DIR ?= deploy

.PHONY: workspace-operator
workspace-operator: ## Build workspace-operator:<VERSION> (linux/amd64) and save to deploy/workspace-operator.tar
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f Dockerfile -t workspace-operator:$(VERSION) .
	@mkdir -p $(IMAGE_DIR)
	$(CONTAINER_TOOL) save -o $(IMAGE_DIR)/workspace-operator.tar workspace-operator:$(VERSION)
	@echo ">> built workspace-operator:$(VERSION) -> $(IMAGE_DIR)/workspace-operator.tar"

.PHONY: workspace-gateway
workspace-gateway: ## Build workspace-gateway:<VERSION> (linux/amd64) and save to deploy/workspace-gateway.tar
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f Dockerfile.workspace-gateway -t workspace-gateway:$(VERSION) .
	@mkdir -p $(IMAGE_DIR)
	$(CONTAINER_TOOL) save -o $(IMAGE_DIR)/workspace-gateway.tar workspace-gateway:$(VERSION)
	@echo ">> built workspace-gateway:$(VERSION) -> $(IMAGE_DIR)/workspace-gateway.tar"

.PHONY: oss-watchdog
oss-watchdog: ## Build oss-watchdog:<VERSION> (linux/amd64) and save to deploy/oss-watchdog.tar
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f Dockerfile.oss-watchdog -t oss-watchdog:$(VERSION) .
	@mkdir -p $(IMAGE_DIR)
	$(CONTAINER_TOOL) save -o $(IMAGE_DIR)/oss-watchdog.tar oss-watchdog:$(VERSION)
	@echo ">> built oss-watchdog:$(VERSION) -> $(IMAGE_DIR)/oss-watchdog.tar"

.PHONY: api-server
# api-server embeds cmd/api-server/portal.html (a prebuilt Vite bundle). Rebuild
# the frontend first so the image never ships a stale portal. Skip with
# SKIP_PORTAL=1 when you already ran `make portal` or have no Node.js env.
API_SERVER_DEPS := $(if $(SKIP_PORTAL),,portal)
api-server: $(API_SERVER_DEPS) ## Build api-server:<VERSION> (linux/amd64) and save to deploy/api-server.tar
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f Dockerfile.api-server -t api-server:$(VERSION) .
	@mkdir -p $(IMAGE_DIR)
	$(CONTAINER_TOOL) save -o $(IMAGE_DIR)/api-server.tar api-server:$(VERSION)
	@echo ">> built api-server:$(VERSION) -> $(IMAGE_DIR)/api-server.tar"

.PHONY: migrate-server
migrate-server: ## Build migrate-server:<VERSION> (linux/amd64) and save to deploy/migrate-server.tar
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f Dockerfile.migrate-server -t migrate-server:$(VERSION) .
	@mkdir -p $(IMAGE_DIR)
	$(CONTAINER_TOOL) save -o $(IMAGE_DIR)/migrate-server.tar migrate-server:$(VERSION)
	@echo ">> built migrate-server:$(VERSION) -> $(IMAGE_DIR)/migrate-server.tar"

.PHONY: oss-migrate-server
oss-migrate-server: ## Build oss-migrate-server:<VERSION> (linux/amd64) and save to deploy/oss-migrate-server.tar
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f Dockerfile.oss-migrate-server -t oss-migrate-server:$(VERSION) .
	@mkdir -p $(IMAGE_DIR)
	$(CONTAINER_TOOL) save -o $(IMAGE_DIR)/oss-migrate-server.tar oss-migrate-server:$(VERSION)
	@echo ">> built oss-migrate-server:$(VERSION) -> $(IMAGE_DIR)/oss-migrate-server.tar"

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
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name agent-deploy-builder
	$(CONTAINER_TOOL) buildx use agent-deploy-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm agent-deploy-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > deploy/install.yaml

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

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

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
CONTROLLER_TOOLS_VERSION ?= v0.21.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.12.2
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
$(shell GOWORK=$(GOWORK) go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
