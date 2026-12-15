IMG ?= controller:latest
CONTAINER_TOOL ?= docker
PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.37.1

ENVTEST = go run -mod=vendor ${PROJECT_DIR}/vendor/sigs.k8s.io/controller-runtime/tools/setup-envtest
GOLANGCI_LINT = go run -mod=vendor ${PROJECT_DIR}/vendor/github.com/golangci/golangci-lint/v2/cmd/golangci-lint

HOME ?= /tmp/kubebuilder-testing
ifeq ($(HOME), /)
HOME = /tmp/kubebuilder-testing
endif

.PHONY: help all verify test build operator migration manifests-gen ocp-manifests unit e2e run fmt vet lint vendor image push aws-cluster azure-cluster gcp-cluster powervs-cluster vsphere-cluster
.DEFAULT_GOAL := build

help: ## Display this help message
	@echo "Available targets:"
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

all: build ## Build all binaries

verify-%:
	make $*
	./hack/verify-diff.sh

verify: generate fmt lint verify-ocp-manifests ## Run formatting and linting checks

test: verify unit ## Run verification and unit tests

.PHONY: generate
generate:
	go generate ./...

build: generate bin/capi-operator bin/capi-installer bin/capi-controllers bin/machine-api-migration bin/crd-compatibility-checker bin/crd-compatibility-checker-operator bin/upgradeable-payload-images-extractor bin/upgradeable-compatibility-requirements bin/cluster-capi-operator-tests-ext manifests-gen ## Build all binaries

clean:
	rm -rf bin/*

# Ensure bin directory exists for build outputs
bin/:
	mkdir -p bin

.PHONY: manifests-gen
manifests-gen: | bin/ ## Build manifests-gen binary
	cd manifests-gen && go build -o ../bin/manifests-gen && cd ..

ocp-manifests: manifests-gen ## Generate admission policy profiles for image embedding
	./bin/manifests-gen \
		--manifests-path ./capi-operator-manifests \
		--profile-name default \
		--kustomize-dir ./ocp-manifests-input/default \
		--name cluster-capi-operator \
		--preserve-resource-requests \
		--install-order 30 \
		--self-image-ref registry.ci.openshift.org/openshift:cluster-capi-operator
	./bin/manifests-gen \
		--manifests-path ./capi-operator-manifests \
		--profile-name aws \
		--kustomize-dir ./admission-policies/aws \
		--name cluster-capi-operator \
		--platform AWS \
		--install-order 30
	./bin/manifests-gen \
		--manifests-path ./capi-operator-manifests \
		--profile-name vsphere \
		--kustomize-dir ./admission-policies/vsphere \
		--name cluster-capi-operator \
		--platform VSphere \
		--install-order 30

bin/%: FORCE | bin/
	go build -o "$@" "./cmd/$*"

bin/cluster-capi-operator-tests-ext: FORCE | bin/ ## Build tests extension binary
	go build -mod=vendor \
		-o bin/cluster-capi-operator-tests-ext \
		./openshift-tests-extension/cmd/

.PHONY: localtestenv
localtestenv: .localtestenv

.localtestenv: Makefile ## Set up local test environment
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path --bin-dir $(PROJECT_DIR)/bin --index https://raw.githubusercontent.com/openshift/api/master/envtest-releases.yaml)"; \
	echo "KUBEBUILDER_ASSETS=$${KUBEBUILDER_ASSETS}" > $@

TEST_DIRS ?= ./cmd/... ./pkg/... ./manifests-gen/...
# test-e2e-diagnostics needs no envtest assets, so it is safe as a
# prerequisite of unit: it runs the e2e package's no-cluster tests, which
# TEST_DIRS deliberately excludes because e2e/e2e_test.go needs a live
# cluster.
unit: .localtestenv test-e2e-diagnostics ## Run unit tests
	./hack/test.sh "$(TEST_DIRS)" 40m

.PHONY: test-e2e-diagnostics
test-e2e-diagnostics: ## Run e2e unit tests (no cluster required)
	go test -count=1 -race -run 'TestDiagnostics|TestProviderVMStable|TestVSphereRoundTripCleanup|TestIsMicroShiftCluster|TestClustersCRDFromManifests|TestNextMinorVersion|TestRemoveSpecPropertyFromAllVersions|TestTargetUpdateOffered|TestDigestPinnedReleaseRef|TestDetermineRegistryAuthFilePath|TestOCAuthArgs|TestResolveAWSMachineTemplateForMachineSet|TestWaitForMachineSetAWSMachineTemplateFollowsReplacedReference|TestCheckNonTerminalPodsRunning' ./e2e/...

.PHONY: e2e
e2e: ## Run e2e tests against active kubeconfig
	# --tags=e2e excludes e2e_diagnostics_test.go (//go:build !e2e) which
	# runs separately via test-e2e-diagnostics without a cluster.
	GINKGO_EXTRA_ARGS="--tags=e2e $(GINKGO_EXTRA_ARGS)" ./hack/test.sh "./e2e/..." 120m

run: ## Run the operator against the configured Kubernetes cluster
	oc -n openshift-cluster-api patch lease cluster-capi-operator-leader -p '{"spec":{"acquireTime": null, "holderIdentity": null, "renewTime": null}}' --type=merge
	go run cmd/cluster-capi-operator/main.go --images-json=./dev-images.json --leader-elect=true --leader-elect-lease-duration=120s --namespace="openshift-cluster-api" --leader-elect-resource-namespace="openshift-cluster-api"

fmt: ## Format Go code
	$(call ensure-home, ${GOLANGCI_LINT} run ./... --fix)

# The lint test container is guaranteed 1 CPU (it has no CPU limit) with a 6Gi memory
# limit, while the CI builder image exports GOMAXPROCS=8. Unbounded, the linter runs
# ~8-way against a 1-CPU budget, which multiplies total CPU work without buying wall
# time and can result in process starvation leading to errors.
# Override locally with e.g. `make lint LINT_CONCURRENCY=8 LINT_ENV=`.
LINT_CONCURRENCY ?= 2
LINT_ENV ?= GOMEMLIMIT=5GiB

lint: ## Run linter checks
	$(call ensure-home, ${LINT_ENV} ${GOLANGCI_LINT} run --concurrency ${LINT_CONCURRENCY} ./...)

vendor: ## Vendor dependencies
	./hack/vendor.sh

image: ## Build the container image
	$(CONTAINER_TOOL) build -f Dockerfile.rhel -t ${IMG} .

push: ## Push the container image
	$(CONTAINER_TOOL) push ${IMG}

aws-cluster: ## Create an AWS cluster for testing
	./hack/clusters/create-aws.sh

azure-cluster: ## Create an Azure cluster for testing
	./hack/clusters/create-azure.sh

gcp-cluster: ## Create a GCP cluster for testing
	./hack/clusters/create-gcp.sh

powervs-cluster: ## Create a PowerVS cluster for testing
	./hack/clusters/create-powervs.sh

vsphere-cluster: ## Create a vSphere cluster for testing
	./hack/clusters/create-vsphere.sh

define ensure-home
	@ export HOME=$${HOME:=/tmp/kubebuilder-testing}; \
	if [ "$${HOME}" = "/" ]; then \
	  export HOME=/tmp/kubebuilder-testing; \
	fi; \
	$(1)
endef

.PHONY: FORCE
FORCE:
