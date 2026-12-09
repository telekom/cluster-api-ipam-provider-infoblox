# Image URL to use all building/pushing image targets
IMG ?= ghcr.io/telekom/cluster-api-ipam-provider-infoblox
TARGETPLATFORM ?= linux/amd64

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.36

## Tool Versions
CONTROLLER_GEN_VERSION ?= $(shell sed -n 's/.*sigs.k8s.io\/controller-tools \(.*\)/\1/p' go.mod)
KUSTOMIZE_VERSION ?= v4.5.7
ENVTEST_VERSION ?= $(shell sed -n 's/.*sigs.k8s.io\/controller-runtime\/tools\/setup-envtest \(.*\)/\1/p' go.mod)
GO_LICENSES_VERSION ?= v1.6.0
# CI pins golangci-lint in its workflow, so read the version from there. `make lint` then runs the
# same version as the pull request check.
GOLANGCI_LINT_VERSION ?= $(shell sed -n 's/^ *version: \(v[0-9][^ ]*\)/\1/p' .github/workflows/pullrequests.yaml | head -n1)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

HACK_BIN=$(shell pwd)/hack/bin

# Setting SHELL to bash allows bash commands to be executed by recipes.
# This is a requirement for 'setup-envtest.sh' in the test target.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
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
generate: controller-gen ## Generate DeepCopy implementations and mocks.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."
	go generate ./...

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...
	go -C api fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...
	go -C api vet ./...
	go vet -tags integration ./test/integration/...

.PHONY: lint
lint: golangci-lint ## Run golangci-lint, the same linters CI runs.
	$(GOLANGCI_LINT) run ./...
	cd api && $(GOLANGCI_LINT) run ./...

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint and apply the fixes it can make itself.
	$(GOLANGCI_LINT) run --fix ./...
	cd api && $(GOLANGCI_LINT) run --fix ./...

# Extra flags passed to `go test`. Override to customize, e.g.:
#   make test TEST_ARGS="-shuffle=1234567890"   # replay a specific shuffle seed
#   make test TEST_ARGS=""                       # disable race detector and shuffling
TEST_ARGS ?= -race -shuffle=on

.PHONY: test-integration
test-integration: fmt vet ## Run the tests against a live Infoblox instance - the instance must be configured, see .testenv.example.
	go test -tags integration ./test/integration/infoblox/... $(TEST_ARGS) -coverpkg ./pkg/infoblox/... -coverprofile cover.out

.PHONY: test
test: manifests generate fmt vet envtest ## Run all tests that need no live Infoblox instance.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" go test ./... $(TEST_ARGS) -coverprofile cover.out
	go -C api test ./... $(TEST_ARGS)

.PHONY: test-all
test-all: manifests generate fmt vet envtest ## Run all tests, including the ones against a live Infoblox instance.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" go test -tags integration ./... $(TEST_ARGS) -coverprofile cover.out
	go -C api test ./... $(TEST_ARGS)

##@ Build

.PHONY: build
build: generate fmt vet ## Build manager binary.
	go build -o bin/manager main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./main.go

.PHONY: docker-build
docker-build: test docker-licenses ## Build docker image with the manager.
	docker build --platform ${TARGETPLATFORM}  -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	docker push ${IMG}

##@ Release

RELEASE_TAG ?= $(shell git describe --tags --match 'v[0-9]*' --abbrev=0 2>/dev/null)

RELEASE_DIR ?= out/ipam-infoblox/$(RELEASE_TAG)

$(RELEASE_DIR):
	mkdir -p $(RELEASE_DIR)/

.PHONY: release
release: clean-release
	@if [ -z "${RELEASE_TAG}" ]; then echo "RELEASE_TAG is not set"; exit 1; fi
	@if ! [ -z "$$(git status --porcelain)" ]; then echo "Your local git repository contains uncommitted changes, use git clean before proceeding."; exit 1; fi
	git checkout "${RELEASE_TAG}"
	$(MAKE) set-manifest-image MANIFEST_IMG=$(IMG) MANIFEST_TAG=$(RELEASE_TAG)
	$(MAKE) set-manifest-pull-policy PULL_POLICY=IfNotPresent
	$(MAKE) release-manifests
	$(MAKE) release-metadata
	$(MAKE) licenses-report
	$(MAKE) clean-release-git

.PHONY: clean-release
clean-release:
	rm -rf $(RELEASE_DIR)

.PHONY: clean-release-git
clean-release-git: ## Restores the git files usually modified during a release
	git restore ./*manager_image_patch.yaml

.PHONY: release-manifests
release-manifests: kustomize $(RELEASE_DIR)
	$(KUSTOMIZE) build config/default > $(RELEASE_DIR)/ipam-components.yaml

.PHONY: check-metadata
check-metadata: ## Verify metadata.yaml has a releaseSeries for RELEASE_TAG.
	@if [ -z "${RELEASE_TAG}" ]; then echo "RELEASE_TAG is not set"; exit 1; fi
	go run ./hack/metadata-version-validator --file metadata.yaml --version "$(RELEASE_TAG)"

.PHONY: release-metadata
release-metadata: check-metadata
	cp metadata.yaml $(RELEASE_DIR)/metadata.yaml

licenses-report: go-licenses
	rm -rf $(RELEASE_DIR)/licenses
	$(GO_LICENSES) save --save_path $(RELEASE_DIR)/licenses ./...
	$(GO_LICENSES) report --template hack/licenses.md.tpl ./... > $(RELEASE_DIR)/licenses/licenses.md
	(cd $(RELEASE_DIR)/licenses && tar -czf ../licenses.tar.gz *)

# Docker-specific license collection: saves to a stable, non-versioned path
# that matches the COPY instruction in the Dockerfile.
DOCKER_LICENSES_DIR = out/ipam-infoblox/licenses
.PHONY: docker-licenses
docker-licenses: go-licenses ## Collect dependency licenses for the Docker image build.
	rm -rf $(DOCKER_LICENSES_DIR)
	$(GO_LICENSES) save --save_path $(DOCKER_LICENSES_DIR) ./...
	$(GO_LICENSES) report --template hack/licenses.md.tpl ./... > $(DOCKER_LICENSES_DIR)/licenses.md

##@ Release Utils

.PHONY: set-manifest-pull-policy
set-manifest-pull-policy:
	$(info Updating kustomize pull policy file for manager resources)
	sed -i'' -e 's@imagePullPolicy: .*@imagePullPolicy: '"$(PULL_POLICY)"'@' ./config/default/manager_image_patch.yaml

.PHONY: set-manifest-image
set-manifest-image:
	$(info Updating kustomize image patch file for manager resource)
	sed -i'' -e 's@image: .*@image: '"${MANIFEST_IMG}:$(MANIFEST_TAG)"'@' ./config/default/manager_image_patch.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | kubectl apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | kubectl apply -f -

.PHONY: undeploy
undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

CONTROLLER_GEN = $(HACK_BIN)/controller-gen
.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(HACK_BIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_GEN_VERSION))

KUSTOMIZE = $(HACK_BIN)/kustomize
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(HACK_BIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v4,$(KUSTOMIZE_VERSION))

ENVTEST = $(HACK_BIN)/setup-envtest
.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(HACK_BIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

GO_LICENSES = $(HACK_BIN)/go-licenses
.PHONY: go-licenses
go-licenses: $(GO_LICENSES) ## Download go-licenses locally if necessary.
$(GO_LICENSES): $(HACK_BIN)
	$(call go-install-tool,$(GO_LICENSES),github.com/google/go-licenses,$(GO_LICENSES_VERSION))

GOLANGCI_LINT = $(HACK_BIN)/golangci-lint
.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(HACK_BIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

$(HACK_BIN):
	mkdir -p $(HACK_BIN)

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary (ideally with version)
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@([ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(HACK_BIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
}) ;\
ln -sf $(1)-$(3) $(1)
endef

.PHONY: verify-api-require
verify-api-require: ## Fail unless go.mod requires the api module at RELEASE_TAG (see api-release-pin).
	@# The tag comes from the environment (make exports command-line variables), not
	@# from recipe text, and must be SemVer. Only require directives count: awk compares
	@# exact fields, so exclude/replace/retract entries cannot satisfy the pin.
	@printf '%s\n' "$$RELEASE_TAG" | grep -qE '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$$' || \
		{ echo "usage: make verify-api-require RELEASE_TAG=vX.Y.Z (a SemVer tag)" >&2; exit 1; }
	@if ! awk -v m=github.com/telekom/cluster-api-ipam-provider-infoblox/api -v v="$$RELEASE_TAG" ' \
		{ sub(/\/\/.*/, ""); n = split($$0, f, " ") } \
		n == 1 && f[1] == ")" { blk = ""; next } \
		n == 2 && f[2] == "(" { blk = f[1]; next } \
		blk == "require" && n == 2 && f[1] == m && f[2] == v { ok = 1 } \
		blk == "" && n == 3 && f[1] == "require" && f[2] == m && f[3] == v { ok = 1 } \
		END { exit !ok }' go.mod; then \
		echo "go.mod must require github.com/telekom/cluster-api-ipam-provider-infoblox/api $$RELEASE_TAG: consumers of the root module resolve the api module from that tag." >&2; \
		echo "Run: make api-release-pin RELEASE_TAG=$$RELEASE_TAG, commit, then tag." >&2; \
		exit 1; \
	fi

.PHONY: api-release-pin
api-release-pin: ## Pin go.mod to the api module at RELEASE_TAG before tagging a release.
	@test -n "$(RELEASE_TAG)" || { echo "usage: make api-release-pin RELEASE_TAG=vX.Y.Z" >&2; exit 1; }
	go mod edit -require=github.com/telekom/cluster-api-ipam-provider-infoblox/api@$(RELEASE_TAG)
