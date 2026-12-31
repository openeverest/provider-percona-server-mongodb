## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

RELEASE_VERSION ?= v0.0.0-$(shell git rev-parse --short HEAD)
RELEASE_FULLCOMMIT ?= $(shell git rev-parse HEAD)

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Image URL to use all building/pushing image targets
IMG ?= ghcr.io/openeverest/provider-percona-server-mongodb-dev:latest

# Image URL for OpenEverest controller used in integration tests (must be pre-built).
OPENEVEREST_CONTROLLER_IMG ?= ghcr.io/openeverest/openeverest-controller-dev:0.0.0

# Commit of openeverest/openeverest pinned in go.mod (a tag or a pseudo-version).
# CI builds OpenEverest from it. Override it (e.g. OPENEVEREST_REF=main) to
# build against another core ref.
OPENEVEREST_REF ?= $(shell sed -n 's/.*"Hash":"\([0-9a-f]*\)".*/\1/p' \
	"$$(go mod download -json github.com/openeverest/openeverest/api/v2 | sed -n 's/.*"Info": "\(.*\)",/\1/p')")

# Split IMG into repository and tag for Helm values
_IMG_REPO = $(firstword $(subst :, ,$(IMG)))
_IMG_TAG  = $(lastword $(subst :, ,$(IMG)))

# controller-gen version
CONTROLLER_TOOLS_VERSION ?= v0.18.0
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)

# yq version for YAML processing
YQ_VERSION ?= v4.44.6
YQ ?= $(LOCALBIN)/yq-$(YQ_VERSION)

# Helm chart directory
CHART_DIR ?= charts/provider-percona-server-mongodb

# k3d cluster name (must match dev/k3d_config.yaml metadata.name)
K3D_CLUSTER_NAME ?= provider-psmdb-test

# PSMDB operator version used for CRD installation in CI
PSMDB_OPERATOR_VERSION ?= 1.24.0

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: lint
lint: ## Run golangci-lint.
	go tool golangci-lint run ./...

.PHONY: run
run: generate ## Run the provider locally, without the admission webhook (it needs the chart's certificate).
	go run cmd/provider/main.go --admission=false

##@ Code Generation

.PHONY: manifests
manifests: controller-gen ## Generate RBAC manifests using controller-gen from kubebuilder markers.
	$(CONTROLLER_GEN) rbac:roleName=manager-role paths="./..." output:rbac:dir=config/rbac

.PHONY: operator-crds
operator-crds: ## Copy the CRDs of the Percona Operator for MongoDB version pinned in go.mod.
	@install -m 0644 "$$(go list -m -f '{{.Dir}}' github.com/percona/percona-server-mongodb-operator)/deploy/crd.yaml" internal/operatorcrds/crd.yaml

.PHONY: helm-sync-rbac
helm-sync-rbac: yq ## Sync generated RBAC rules into the Helm chart.
	@echo "Syncing RBAC rules from config/rbac/role.yaml to Helm chart..."
	@$(YQ) '.rules' config/rbac/role.yaml > $(CHART_DIR)/generated/rbac-rules.yaml
	@echo "Done."

.PHONY: generate
generate: manifests operator-crds helm-sync-rbac ## Run all code generation (RBAC + operator CRDs + Helm sync + provider spec and docs/reference.md from definition/).
	go generate ./...
	@echo "All generation complete."

GENERATED_PATHS = config/ definition/ internal/operatorcrds/ $(CHART_DIR)/generated/ docs/ $(CHART_DIR)/Chart.yaml \
	$(CHART_DIR)/templates/_openeverest_contract.tpl $(CHART_DIR)/templates/openeverest-compat-check.yaml

.PHONY: verify
verify: ## Verify that generated files are up-to-date and the chart is stamped with the OpenEverest it is built against (for CI).
	@$(MAKE) generate
	@if [ -z "$$(git status --porcelain -- $(GENERATED_PATHS))" ]; then \
		echo "Generated files are up-to-date."; \
	else \
		echo "ERROR: Generated files are out of date. Run 'make generate' and commit the changes."; \
		git status --short -- $(GENERATED_PATHS); \
		git diff -- $(filter-out internal/operatorcrds/,$(GENERATED_PATHS)); \
		git diff --stat -- internal/operatorcrds/; \
		exit 1; \
	fi
	go tool provider-sdk verify --chart-dir $(CHART_DIR)

##@ Release

.PHONY: bump
bump: yq ## Set the provider release to VERSION in Chart.yaml and regenerate; commit the result, then tag vVERSION.
	@if [ -z "$(VERSION)" ]; then echo "Usage: make bump VERSION=X.Y.Z"; exit 1; fi
	$(YQ) -i '.version = "$(VERSION)" | .appVersion = "$(VERSION)"' $(CHART_DIR)/Chart.yaml
	@$(MAKE) generate

##@ Testing

.PHONY: test-unit
test-unit: ## Run Go unit tests.
	go test -v -race -coverprofile=coverage.out ./...

.PHONY: test-chart
test-chart: yq ## Check the default presets the chart renders (needs `helm dependency build $(CHART_DIR)` first).
	YQ=$(YQ) hack/test-chart.sh $(CHART_DIR)

.PHONY: test-integration
test-integration: ## Run all integration tests against K8S cluster.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration

.PHONY: test-integration-core
test-integration-core: ## Run core integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core

.PHONY: test-integration-core-replicaset
test-integration-core-replicaset: ## Run core replicaset integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/replicaset

.PHONY: test-integration-core-sharded
test-integration-core-sharded: ## Run core sharded integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/sharded

.PHONY: test-integration-core-tls
test-integration-core-tls: ## Run core TLS integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/tls

.PHONY: test-integration-core-hidden
test-integration-core-hidden: ## Run core hidden members integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/hidden

.PHONY: test-integration-core-admission
test-integration-core-admission: ## Run admission webhook integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/admission

.PHONY: test-integration-core-defaults
test-integration-core-defaults: ## Run minimal Instance (GA default values) integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/defaults

.PHONY: test-integration-core-maintenance
test-integration-core-maintenance: ## Run maintenance (crVersion convergence) integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/maintenance

.PHONY: test-integration-core-maintenance-sidecar
test-integration-core-maintenance-sidecar: ## Run maintenance (exporter sidecar image) integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/core/maintenance-sidecar

.PHONY: test-integration-monitoring-bindings
test-integration-monitoring-bindings: ## Run MonitoringBinding (spec.monitoring.destinations) integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/monitoring/bindings

.PHONY: test-integration-monitoring-metrics-policy
test-integration-monitoring-metrics-policy: ## Run metrics source policy (spec.monitoring.sources.metrics) integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/monitoring/metrics-policy

.PHONY: test-integration-backup
test-integration-backup: ## Run backup integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/backup

.PHONY: test-integration-backup-datasource
test-integration-backup-datasource: ## Run backup datasource integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/backup/datasource

.PHONY: test-integration-backup-restore-parameters
test-integration-backup-restore-parameters: ## Run restore parameters (selective restore, replset remapping) integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/backup/restore-parameters

.PHONY: test-integration-backup-agent-parameters
test-integration-backup-agent-parameters: ## Run backupAgent component advanced PBM parameters integration tests.
	. ./test/vars.sh && chainsaw test --config ./test/integration/.chainsaw.yaml ./test/integration/backup/agent-parameters

.PHONY: test-e2e-cluster
test-e2e-cluster: ## Run E2E cluster tests (requires PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster

.PHONY: test-e2e-cluster-datasource-backup
test-e2e-cluster-datasource-backup: ## Run backup datasource (seed from Backup CR) e2e-cluster test (requires a running PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/datasource/backup

.PHONY: test-e2e-cluster-backup-import
test-e2e-cluster-backup-import: ## Run backup import test.
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/backup/import

.PHONY: test-e2e-cluster-hidden
test-e2e-cluster-hidden: ## Run hidden members e2e-cluster test (requires a running PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/hidden

.PHONY: test-e2e-cluster-retention
test-e2e-cluster-retention: ## Run storage retention e2e-cluster test on a replica set (requires a running PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/retention/replicaset

.PHONY: test-e2e-cluster-retention-sharded
test-e2e-cluster-retention-sharded: ## Run storage retention e2e-cluster test on a sharded cluster (requires a running PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/retention/sharded

.PHONY: test-e2e-cluster-storage-scaling
test-e2e-cluster-storage-scaling: ## Run storage scaling tests (requires PSMDB operator and an expandable CSI driver).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/storage-scaling

.PHONY: test-e2e-cluster-vpa
test-e2e-cluster-vpa: ## Run VPA recommendation e2e-cluster test (requires a running PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/vpa

.PHONY: test-e2e-cluster-versions
test-e2e-cluster-versions: ## Run version-matrix e2e-cluster test, one build per series (requires a running PSMDB operator).
	. ./test/vars.sh && chainsaw test --config ./test/e2e-cluster/.chainsaw.yaml ./test/e2e-cluster/versions

.PHONY: test-e2e
test-e2e: ## Run Playwright E2E tests against a running Everest UI (http://localhost:8080).
	cd test/e2e && npm ci && npx playwright test

.PHONY: load-image
load-image: ## Import the provider image (IMG) into the k3d cluster.
	k3d image import ${IMG} -c ${K3D_CLUSTER_NAME}

.PHONY: openeverest-ref
openeverest-ref: ## Print the openeverest/openeverest commit CI builds OpenEverest from (OPENEVEREST_REF).
	@test -n "$(OPENEVEREST_REF)" || { echo "cannot resolve the openeverest/openeverest commit pinned in go.mod" >&2; exit 1; }
	@echo $(OPENEVEREST_REF)

.PHONY: load-openeverest-controller-image
load-openeverest-controller-image: ## Import the OpenEverest controller image into the k3d cluster.
	k3d image import ${OPENEVEREST_CONTROLLER_IMG} -c ${K3D_CLUSTER_NAME}

.PHONY: install-crds
install-crds: ## Install the OpenEverest CRDs of the core version pinned in go.mod, and the PSMDB CRDs.
	go mod download github.com/openeverest/openeverest/api/v2
	kubectl apply --server-side --force-conflicts -f "$$(go list -m -f '{{.Dir}}' github.com/openeverest/openeverest/api/v2)/crds"
	curl -fsSL https://raw.githubusercontent.com/percona/percona-server-mongodb-operator/v$(PSMDB_OPERATOR_VERSION)/deploy/crd.yaml \
		| kubectl apply --server-side -f -

.PHONY: deploy-provider-ci
deploy-provider-ci: ## Deploy the provider via Helm for CI (IMG must already be imported into k3d).
	helm repo add percona https://percona.github.io/percona-helm-charts/
	helm dependency build $(CHART_DIR)
	helm upgrade --install provider-percona-server-mongodb $(CHART_DIR) \
		--create-namespace \
		--namespace provider-system \
		--set image.repository=$(_IMG_REPO) \
		--set image.tag=$(_IMG_TAG) \
		--set image.pullPolicy=Never \
		--set operator.replicaCount=0 \
		--wait --timeout 2m

.PHONY: deploy-provider-e2e
deploy-provider-e2e: ## Deploy the provider with PSMDB operator for E2E tests.
	helm repo add percona https://percona.github.io/percona-helm-charts/
	helm dependency build $(CHART_DIR)
	helm upgrade --install provider-percona-server-mongodb $(CHART_DIR) \
		--create-namespace \
		--namespace provider-system \
		--set image.repository=$(_IMG_REPO) \
		--set image.tag=$(_IMG_TAG) \
		--set image.pullPolicy=Never \
		--set operator.replicaCount=1 \
		--wait --timeout 5m
	kubectl wait --for condition=available --timeout=120s deploy/provider-percona-server-mongodb-operator -n provider-system

##@ Helm

.PHONY: helm-install
helm-install: ## Install the provider using Helm.
	helm install provider-percona-server-mongodb $(CHART_DIR) --create-namespace

.PHONY: helm-upgrade
helm-upgrade: ## Upgrade the provider using Helm.
	helm upgrade provider-percona-server-mongodb $(CHART_DIR)

.PHONY: helm-uninstall
helm-uninstall: ## Uninstall the provider using Helm.
	helm uninstall provider-percona-server-mongodb

.PHONY: helm-template
helm-template: ## Render Helm chart templates locally (dry-run).
	helm template provider-percona-server-mongodb $(CHART_DIR)

##@ Local Development Cluster

.PHONY: k3d-cluster-up
k3d-cluster-up: ## Create a K8S cluster for testing.
	$(info Creating K3D cluster for testing)
	k3d cluster create --config ./dev/k3d_config.yaml

.PHONY: k3d-cluster-down
k3d-cluster-down: ## Delete the K8S test cluster.
	$(info Destroying K3D test cluster)
	k3d cluster delete --config ./dev/k3d_config.yaml

.PHONY: k3d-cluster-reset
k3d-cluster-reset: k3d-cluster-down k3d-cluster-up ## Reset the K8S cluster for testing.

##@ Tilt Development

.PHONY: dev-up
dev-up: k3d-cluster-up ## Create the k3d cluster and start the Tilt dev environment.
	tilt up -f dev/Tiltfile

.PHONY: dev-down
dev-down: ## Stop the Tilt dev environment (keeps the cluster).
	tilt down -f dev/Tiltfile

.PHONY: dev-destroy
dev-destroy: k3d-cluster-down ## Stop Tilt and delete the k3d cluster.

##@ Build

LD_FLAGS = -X 'github.com/openeverest/provider-percona-server-mongodb/cmd/provider.Version=$(RELEASE_VERSION)' \
	-X 'github.com/openeverest/provider-percona-server-mongodb/cmd/provider.FullCommit=$(RELEASE_FULLCOMMIT)'

.PHONY: build-helper
build-helper: generate $(LOCALBIN) ## Build provider binary (helper).
	go build -v -ldflags "$(LD_FLAGS)" -o bin/provider cmd/provider/main.go

.PHONY: build
build: LD_FLAGS += -s -w
build: build-helper ## Build provider binary.

.PHONY: rc
rc: build-helper ## Build provider RC binary.

.PHONY: release
release: LD_FLAGS += -s -w
release: build-helper ## Build provider release binary. (Use for building release only!)

.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image.
	$(CONTAINER_TOOL) push ${IMG}

##@ Tool Dependencies

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Install controller-gen.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: yq
yq: $(YQ) ## Install yq.
$(YQ): $(LOCALBIN)
	@echo "Installing yq $(YQ_VERSION)..."
	@GOBIN=$(LOCALBIN) go install github.com/mikefarah/yq/v4@$(YQ_VERSION) && mv $(LOCALBIN)/yq $(YQ)

# go-install-tool will 'go install' any package with custom target and target name.
define go-install-tool
@[ -f $(1) ] || { \
set -e; \
package=$(2)@$(3); \
echo "Installing $${package}"; \
GOBIN=$(LOCALBIN) go install $${package}; \
mv -f $$(echo "$(1)" | sed "s/-$(3)$$//") $(1); \
}
endef
