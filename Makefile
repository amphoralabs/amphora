# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 0.0.1

# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# amphora.sh/amphora-bundle:$VERSION and amphora.sh/amphora-catalog:$VERSION.
IMAGE_TAG_BASE ?= amphora.sh/amphora

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:v$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.37.0
# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# Image URL for the proxy binary/image (cmd/proxy).
PROXY_IMG ?= proxy:latest
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.34.1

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
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v -e /e2e -e /deploy -e /test/gateway -e /test/stress) -coverprofile cover.out

.PHONY: test-race
test-race: envtest ## Run the same tests with Go's race detector (needs cgo and a C compiler).
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" CGO_ENABLED=1 go test -race $$(go list ./... | grep -v -e /e2e -e /deploy -e /test/gateway -e /test/stress)

# Utilize Kind or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
# MinIO server for the audit Object Lock tests. MinIO no longer publishes community images; this is
# Chainguard's free rebuild of the upstream server, pinned by digest.
MINIO_IMAGE ?= cgr.dev/chainguard/minio@sha256:7cba7a29c46ea160cf4680fec4071732fb46837c2ef403bd322cd8ed8a7c2589

.PHONY: test-objectlock
test-objectlock: ## Run the audit record's Object Lock store tests against a throwaway MinIO (needs Docker).
	MINIO_IMAGE=$(MINIO_IMAGE) hack/test-objectlock.sh

# e2e runs against its own throwaway kind cluster and its own kubeconfig, so it can never touch
# whatever cluster your ambient kubeconfig points at (the test also refuses any other context).
# Set E2E_KEEP=1 to leave the cluster up for debugging.
E2E_CLUSTER ?= amphora-e2e
E2E_KUBECONFIG ?= $(LOCALBIN)/e2e-kubeconfig

.PHONY: test-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-e2e: kind kustomize
	$(KIND) delete cluster --name $(E2E_CLUSTER) || true
	$(KIND) create cluster --name $(E2E_CLUSTER) --kubeconfig $(E2E_KUBECONFIG) --config test/e2e/kind-config.yaml --wait 180s
	# SHELLFLAGS is -e, so a failing `go test` must not abort the line before the cluster is deleted.
	rc=0; \
	KUBECONFIG=$(E2E_KUBECONFIG) E2E_KIND_CLUSTER=$(E2E_CLUSTER) KIND=$(KIND) KUSTOMIZE=$(KUSTOMIZE) \
		go test ./test/e2e/ -v -ginkgo.v -timeout 33m || rc=$$?; \
	if [ -z "$(E2E_KEEP)" ]; then $(KIND) delete cluster --name $(E2E_CLUSTER); fi; exit $$rc

# Installs the manifests that ship in config/ (config/samples/podtls) onto a throwaway kind
# cluster with a real cert-manager (fetched from the network), and checks that it works. Slower
# than test-e2e and needs network access; uses its own kubeconfig and refuses any other context.
# DEPLOY_RELEASE_TAG=v0.1.0-alpha.1 installs the PUBLISHED images from ghcr.io instead of building them.
# INSTALL=helm installs and uninstalls with the Helm chart (charts/amphora) instead of kustomize.
DEPLOY_CLUSTER ?= amphora-deploy
DEPLOY_KUBECONFIG ?= $(LOCALBIN)/deploy-kubeconfig
DEPLOY_TIMEOUT ?= 30m
# DEPLOY_KIND_CONFIG, when set, is the kind cluster config (default: one node).
DEPLOY_KIND_CONFIG ?=

.PHONY: test-deploy
test-deploy: kind kustomize $(if $(filter helm,$(INSTALL)),helm)
	$(KIND) delete cluster --name $(DEPLOY_CLUSTER) || true
	$(KIND) create cluster --name $(DEPLOY_CLUSTER) --kubeconfig $(DEPLOY_KUBECONFIG) --wait 120s \
		$(if $(DEPLOY_KIND_CONFIG),--config $(DEPLOY_KIND_CONFIG))
	rc=0; \
	KUBECONFIG=$(DEPLOY_KUBECONFIG) DEPLOY_KIND_CLUSTER=$(DEPLOY_CLUSTER) KIND=$(KIND) KUSTOMIZE=$(KUSTOMIZE) \
		DEPLOY_INSTALL=$(INSTALL) HELM=$(HELM) DEPLOY_UPGRADE_FROM=$(DEPLOY_UPGRADE_FROM) DEPLOY_SOAK=$(DEPLOY_SOAK) \
		go test ./test/deploy/ -v -ginkgo.v -timeout $(DEPLOY_TIMEOUT) -ginkgo.timeout $(DEPLOY_TIMEOUT) || rc=$$?; \
	if [ -z "$(E2E_KEEP)" ]; then $(KIND) delete cluster --name $(DEPLOY_CLUSTER); fi; exit $$rc

# The install test, starting from the latest release before this checkout (UPGRADE_FROM, default: the
# newest tag reachable from HEAD): installs that release's published manifests and images, serves a
# model, then upgrades to this checkout while requests flow through the proxy, and checks that none
# failed and the model pod was not restarted. Needs the tags (git fetch --tags) and network access.
UPGRADE_FROM ?= $(shell git describe --tags --abbrev=0 2>/dev/null)
.PHONY: test-upgrade
test-upgrade:
	@test -n "$(UPGRADE_FROM)" || { echo "no release tag found: git fetch --tags, or set UPGRADE_FROM"; exit 1; }
	$(MAKE) test-deploy DEPLOY_CLUSTER=amphora-upgrade DEPLOY_KUBECONFIG=$(LOCALBIN)/upgrade-kubeconfig \
		DEPLOY_UPGRADE_FROM=$(UPGRADE_FROM)

# The install test with a soak added before the uninstall: requests through the proxy every 200ms for
# SOAK_DURATION, with a release of the model every 15m. Fails on any failed request, a restarted
# manager or proxy pod, or a manager or proxy container whose memory keeps growing (soaks of 30m
# or more). Memory samples go to bin/soak-report.tsv. Its cluster has a second node, which holds
# up to 20 more deployments (as many as its CPU has room for) and a pause pool released with the
# model; the leader's reconcile times during the soak go to bin/reconcile-report.tsv.
SOAK_DURATION ?= 1h
SOAK_TIMEOUT ?= 6h
.PHONY: test-soak
test-soak:
	$(MAKE) test-deploy DEPLOY_CLUSTER=amphora-soak DEPLOY_KUBECONFIG=$(LOCALBIN)/soak-kubeconfig \
		DEPLOY_SOAK=$(SOAK_DURATION) DEPLOY_TIMEOUT=$(SOAK_TIMEOUT) DEPLOY_KIND_CONFIG=test/deploy/kind-soak.yaml

# Installs gateway mode from the manifests that ship in config/ (config/samples/gateway and
# config/gateway/$(GATEWAY)) onto a throwaway kind cluster with a real cert-manager and an inference
# gateway (GATEWAY=istio, the default, or GATEWAY=agentgateway), and checks the access check, the
# serving labels and a gradual rollout through the gateway. Needs network access; uses its own
# kubeconfig and refuses any other context.
GATEWAY ?= istio
GATEWAY_CLUSTER ?= amphora-gateway
GATEWAY_KUBECONFIG ?= $(LOCALBIN)/gateway-kubeconfig

.PHONY: test-gateway
test-gateway: kind kustomize $(if $(filter agentgateway,$(GATEWAY)),helm,istioctl)
	$(KIND) delete cluster --name $(GATEWAY_CLUSTER) || true
	$(KIND) create cluster --name $(GATEWAY_CLUSTER) --kubeconfig $(GATEWAY_KUBECONFIG) --wait 120s
	rc=0; \
	KUBECONFIG=$(GATEWAY_KUBECONFIG) GATEWAY_KIND_CLUSTER=$(GATEWAY_CLUSTER) KIND=$(KIND) KUSTOMIZE=$(KUSTOMIZE) \
		GATEWAY=$(GATEWAY) ISTIOCTL=$(ISTIOCTL) HELM=$(HELM) go test ./test/gateway/ -v -ginkgo.v -timeout 40m || rc=$$?; \
	if [ -z "$(E2E_KEEP)" ]; then $(KIND) delete cluster --name $(GATEWAY_CLUSTER); fi; exit $$rc

# A local Amphora to try out, no GPU needed: its own kind cluster, a published release, a
# stand-in model server. Walk-through: docs/try-it-locally.md. DEMO_TAG picks the release.
.PHONY: demo
demo: ## Create a local demo cluster with Amphora installed (see docs/try-it-locally.md). No Go needed.
	hack/demo.sh up

.PHONY: demo-down
demo-down: ## Delete the local demo cluster.
	hack/demo.sh down

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter & yamllint
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: shellcheck
shellcheck: ## Run shellcheck on every tracked shell script (settings in .shellcheckrc).
	git ls-files -z '*.sh' | xargs -0 shellcheck

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: build-proxy
build-proxy: fmt vet ## Build proxy binary.
	go build -o bin/proxy cmd/proxy/main.go

.PHONY: build-audit
build-audit: fmt vet ## Build the amphora-audit CLI (key generation, record verification).
	go build -o bin/amphora-audit ./cmd/amphora-audit

.PHONY: build-modelverify
build-modelverify: fmt vet ## Build the modelverify CLI (checks model files against an OpenSSF model signature).
	go build -o bin/modelverify ./cmd/modelverify

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host (webhooks off: no serving cert locally).
	ENABLE_WEBHOOKS=false go run ./cmd/main.go

.PHONY: run-proxy
run-proxy: fmt vet ## Run the proxy from your host.
	go run ./cmd/proxy

# How long audit entries take to reach an Object Lock bucket (a throwaway MinIO in Docker) with the
# manager's and the proxy's write intervals, against the 99.99% within 5s target; report in
# bin/audit-write-report.tsv. AUDIT_BENCH_DURATION sets the length (default 2m).
AUDIT_BENCH_DURATION ?= 2m
.PHONY: bench-audit
bench-audit: ## Measure audit write delay to an Object Lock bucket (needs Docker).
	AMPHORA_AUDIT_BENCH=1 AMPHORA_AUDIT_BENCH_DURATION=$(AUDIT_BENCH_DURATION) MINIO_IMAGE=$(MINIO_IMAGE) \
		hack/test-objectlock.sh ./internal/audit/ -run '^TestObjectLockWriteDelay$$' -count=1 -v -timeout 2h

.PHONY: test-stress
test-stress: ## Load the proxy's image, held to its shipped limits, beyond them: audit storage outage, callers, streams, connections (Linux, Docker).
	docker build -q -t amphora-proxy:stress -f Dockerfile.proxy .
	STRESS_PROXY_IMAGE=amphora-proxy:stress MINIO_IMAGE=$(MINIO_IMAGE) go test ./test/stress/ -count=1 -v -timeout 15m

.PHONY: bench-proxy
bench-proxy: ## Measure warm-path proxy overhead against the p99 < 15ms target (real TCP + TLS on loopback).
	go test ./internal/proxy/ -run '^$$' -bench WarmPath -benchtime 20000x -cpu 4,16

FUZZTIME ?= 30s
.PHONY: fuzz
fuzz: ## Fuzz every Fuzz* target for FUZZTIME each (default 30s); a failing input is saved under the package's testdata/fuzz.
	@set -e; for f in $$(git ls-files 'internal/*_test.go' 'cmd/*_test.go' | xargs grep -l '^func Fuzz'); do \
		for t in $$(sed -n 's/^func \(Fuzz[A-Za-z0-9_]*\)(.*/\1/p' $$f); do \
			echo "== ./$$(dirname $$f) $$t"; \
			go test ./$$(dirname $$f) -run '^$$' -fuzz "^$$t$$" -fuzztime $(FUZZTIME); \
		done; \
	done

.PHONY: bench-coldstart
bench-coldstart: fmt vet ## Run the concurrent cold-start benchmark (see benchmark/coldstart/README.md).
	go run ./cmd/coldstart-bench -concurrency 1,4,8,16 -o-direct

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: kustomize-check
kustomize-check: kustomize ## Fail if the deployable config (config/default) does not build.
	$(KUSTOMIZE) build config/default | python3 hack/check-rendered.py
	$(KUSTOMIZE) build config/samples/podtls | python3 hack/check-rendered.py
	$(KUSTOMIZE) build config/samples/podtls-callers | python3 hack/check-rendered.py
	$(KUSTOMIZE) build config/samples/gateway | python3 hack/check-rendered.py

CHART_APP_VERSION = $(shell sed -n 's/^appVersion: *//p' charts/amphora/Chart.yaml)
.PHONY: chart
chart: kustomize ## Regenerate the Helm chart (charts/amphora, values schema included) from config/samples/podtls.
	$(KUSTOMIZE) build config/samples/podtls-callers > $(LOCALBIN)/callers.yaml
	$(KUSTOMIZE) build config/samples/podtls | python3 hack/gen-chart.py $(LOCALBIN)/callers.yaml

.PHONY: chart-check
chart-check: kustomize helm ## Fail if the Helm chart is out of date, does not lint, or installs anything but config/samples/podtls.
	@set -e; d=$(LOCALBIN)/chart-check; mkdir -p "$$d"; \
	$(KUSTOMIZE) build config/samples/podtls > "$$d/kustomize.yaml"; \
	$(KUSTOMIZE) build config/samples/podtls-callers > "$$d/callers.yaml"; \
	python3 hack/gen-chart.py "$$d/callers.yaml" "$$d" < "$$d/kustomize.yaml"; \
	diff -r charts/amphora/templates "$$d/templates" && diff charts/amphora/values.yaml "$$d/values.yaml" && \
		diff charts/amphora/values.schema.json "$$d/values.schema.json" || \
		{ echo "charts/amphora is out of date: run make chart"; exit 1; }; \
	$(HELM) lint --strict charts/amphora; \
	for bad in manager.replica=3 manager.replicas=two proxy.image.repository= proxy.callerCertificates.enabled=yes; do \
		if $(HELM) template amphora charts/amphora --set "$$bad" >/dev/null 2>&1; then \
			echo "the values schema accepts --set $$bad"; exit 1; fi; \
	done; \
	$(HELM) template amphora charts/amphora -n amphora-system > "$$d/default.yaml"; \
	$(HELM) template amphora charts/amphora -n amphora-system --set proxy.callerCertificates=null | \
		diff "$$d/default.yaml" - || { echo "the chart needs values an older release does not have"; exit 1; }; \
	$(HELM) template amphora charts/amphora -n amphora-system \
		--set proxy.callerCertificates.enabled=true > "$$d/default-callers.yaml"; \
	$(HELM) template amphora charts/amphora -n other-ns --set proxy.callerCertificates.enabled=true \
		--set manager.image.repository=registry.example/manager,manager.image.tag=t1,manager.replicas=3 \
		--set proxy.image.repository=registry.example/proxy,proxy.image.tag=t2,proxy.replicas=4 \
		--set podTLS.sidecarImage.repository=registry.example/podtls,podTLS.sidecarImage.tag=t3 \
		--set 'manager.extraArgs={--manager-extra=1},proxy.extraArgs={-proxy-extra=1}' \
		--set-json 'manager.resources={"limits":{"memory":"1Gi"}}' --set-json 'proxy.resources={"limits":{"memory":"1Gi"}}' \
		> "$$d/custom.yaml"; \
	python3 hack/check-chart.py "$$d/kustomize.yaml" "$$d/default.yaml" \
		"$$d/callers.yaml" "$$d/default-callers.yaml" "$$d/custom.yaml" $(CHART_APP_VERSION)

.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-build-proxy
docker-build-proxy: ## Build docker image with the proxy.
	$(CONTAINER_TOOL) build -t ${PROXY_IMG} -f Dockerfile.proxy .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: docker-push-proxy
docker-push-proxy: ## Push docker image with the proxy.
	$(CONTAINER_TOOL) push ${PROXY_IMG}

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
	- $(CONTAINER_TOOL) buildx create --name project-v3-builder
	$(CONTAINER_TOOL) buildx use project-v3-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm project-v3-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize-$(KUSTOMIZE_VERSION)
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)
ENVTEST ?= $(LOCALBIN)/setup-envtest-$(ENVTEST_VERSION)
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)
KIND ?= $(LOCALBIN)/kind-$(KIND_VERSION)
ISTIOCTL ?= $(LOCALBIN)/istio-$(ISTIO_VERSION)/bin/istioctl
HELM ?= $(LOCALBIN)/helm-$(HELM_VERSION)

## Tool Versions
KUSTOMIZE_VERSION ?= v5.3.0
CONTROLLER_TOOLS_VERSION ?= v0.22.0
ENVTEST_VERSION ?= v0.25.0
GOLANGCI_LINT_VERSION ?= v2.13.2
KIND_VERSION ?= v0.33.0
ISTIO_VERSION ?= 1.32.2
HELM_VERSION ?= v4.3.3

.PHONY: istioctl
istioctl: $(ISTIOCTL) ## Download istioctl (test-gateway only) locally if necessary, checking its published checksum.
$(ISTIOCTL): $(LOCALBIN)
	@set -e; f=istio-$(ISTIO_VERSION)-linux-amd64.tar.gz; \
	url=https://github.com/istio/istio/releases/download/$(ISTIO_VERSION)/$$f; \
	cd $(LOCALBIN); curl -fsSL -o "$$f" "$$url"; curl -fsSL -o "$$f.sha256" "$$url.sha256"; \
	sha256sum -c "$$f.sha256"; tar -xzf "$$f"; rm -f "$$f" "$$f.sha256"

.PHONY: helm
helm: $(HELM) ## Download helm (chart-check, test-gateway GATEWAY=agentgateway) locally if necessary, checking its published checksum.
$(HELM): $(LOCALBIN)
	@set -e; f=helm-$(HELM_VERSION)-linux-amd64.tar.gz; d=$(LOCALBIN)/helm-$(HELM_VERSION)-unpack; \
	cd $(LOCALBIN); curl -fsSL -o "$$f" "https://get.helm.sh/$$f"; curl -fsSL -o "$$f.sha256sum" "https://get.helm.sh/$$f.sha256sum"; \
	sha256sum -c "$$f.sha256sum"; mkdir -p "$$d"; tar -xzf "$$f" -C "$$d"; mv "$$d/linux-amd64/helm" $(HELM); \
	rm -f "$$f" "$$f.sha256sum"; rm -r "$$d"

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: kind
kind: $(KIND) ## Download kind locally if necessary.
$(KIND): $(LOCALBIN)
	$(call go-install-tool,$(KIND),sigs.k8s.io/kind,$(KIND_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,${GOLANGCI_LINT_VERSION})

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary (ideally with version)
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f $(1) ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv "$$(echo "$(1)" | sed "s/-$(3)$$//")" $(1) ;\
}
endef

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif

.PHONY: bundle
bundle: manifests kustomize operator-sdk ## Generate bundle manifests and metadata, then validate generated files.
	$(OPERATOR_SDK) generate kustomize manifests -q
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/manifests | $(OPERATOR_SDK) generate bundle $(BUNDLE_GEN_FLAGS)
	$(OPERATOR_SDK) bundle validate ./bundle

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	docker build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = $(LOCALBIN)/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/v1.23.0/$${OS}-$${ARCH}-opm ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Build a catalog image by adding bundle images to an empty catalog using the operator package manager tool, 'opm'.
# This recipe invokes 'opm' in 'semver' bundle add mode. For more information on add modes, see:
# https://github.com/operator-framework/community-operators/blob/7f1438c/docs/packaging-operator.md#updating-your-existing-operator
.PHONY: catalog-build
catalog-build: opm ## Build a catalog image.
	$(OPM) index add --container-tool docker --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)
