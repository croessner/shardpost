IMAGE      ?= docker.io/chrroessner/shardpost
TOOLS      ?= docker.io/chrroessner/shardpost-tools
TAG        ?= 0.59.1
TOOLS_TAG  ?= 0.13.0
# Your cluster and overlay: pass CONTEXT and OVERLAY, or set them in local.mk,
# which git ignores. There is no default, so that nothing reaches a cluster
# by accident.
-include local.mk
KUBECTL     = kubectl --context $(or $(CONTEXT),$(error set CONTEXT to the kubectl context of your cluster))
OVERLAY_DIR = $(or $(OVERLAY),$(error set OVERLAY to your overlay, see deploy/overlays/example))

GOLANGCI_LINT_VERSION := 2.14.0
OAPI_CODEGEN          := go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.8.0
ADMIN_API_SPEC        := api/admin/openapi.yaml
ADMIN_API_CONFIG      := api/admin/oapi-codegen.yaml
ADMIN_API_GEN         := internal/adminapi/api.gen.go
LINT_IMAGE ?= shardpost-lint:$(GOLANGCI_LINT_VERSION)


.PHONY: build build-tools push deploy undeploy status lint lint-image lint-local test test-docker test-programs test-programs-ldap contrib-ucm-renew-test contrib-ucm-renew-lint contrib-ucm-renew-build test-static-cluster logs generate check-generate man

build:
	docker build --platform linux/amd64 --build-arg VERSION=$(TAG) -t $(IMAGE):$(TAG) .

build-tools:
	docker build --platform linux/amd64 -f Dockerfile.tools -t $(TOOLS):$(TOOLS_TAG) .

push:
	docker push $(IMAGE):$(TAG)
	docker push $(TOOLS):$(TOOLS_TAG)

deploy:
	$(KUBECTL) apply -k $(OVERLAY_DIR)

undeploy:
	$(KUBECTL) delete -k $(OVERLAY_DIR)

status:
	$(KUBECTL) -n rook-ceph get cephblockpool shardpost-index shardpost-data cephclient shardpost
	$(KUBECTL) -n shardpost get pods,svc

logs:
	$(KUBECTL) -n shardpost logs -l app.kubernetes.io/name=shardpost-server --tail=100 -f

# The admin API code is generated from the OpenAPI contract; the
# generator runs outside the vendor tree (module mode, needs the network).
generate:
	GOFLAGS=-mod=mod $(OAPI_CODEGEN) -config $(ADMIN_API_CONFIG) $(ADMIN_API_SPEC)

# Fails when the committed generated code does not match the contract.
check-generate:
	@tmp=$$(mktemp -d) && sed "s#^output:.*#output: $$tmp/api.gen.go#" $(ADMIN_API_CONFIG) > $$tmp/config.yaml \
		&& GOFLAGS=-mod=mod $(OAPI_CODEGEN) -config $$tmp/config.yaml $(ADMIN_API_SPEC) \
		&& cmp -s $$tmp/api.gen.go $(ADMIN_API_GEN); rc=$$?; rm -rf $$tmp; \
		if [ $$rc -ne 0 ]; then echo "$(ADMIN_API_GEN) is stale, run make generate"; exit 1; fi

# man renders every manual page and fails on a formatting error. Needs
# mandoc or groff; on macOS man(1) is mandoc.
man:
	@for f in docs/man/man1/*.1; do \
		out=$$(man ./$$f 2>&1 >/dev/null) || exit 1; \
		if [ -n "$$out" ]; then echo "$$f: $$out"; exit 1; fi; \
	done; \
	echo "manual pages ok"

lint: lint-image
	docker run --rm --platform linux/amd64 --user $$(id -u):$$(id -g) \
		-v $(CURDIR):/src -v shardpost-lint-cache:/cache -w /src \
		$(LINT_IMAGE) run --build-tags tentacle ./...

# The lint image carries librados-devel (the cgo packages need it to
# type-check) and the pinned golangci-lint; rebuilt only when missing.
lint-image:
	@docker image inspect $(LINT_IMAGE) >/dev/null 2>&1 || \
		docker build --platform linux/amd64 -f Dockerfile.lint \
			--build-arg GOLANGCI_LINT_VERSION=$(GOLANGCI_LINT_VERSION) -t $(LINT_IMAGE) .

# Host variant for Linux machines that have librados-devel installed.
lint-local:
	@golangci-lint version | grep -q 'version $(GOLANGCI_LINT_VERSION) ' || (echo 'wrong golangci-lint version'; exit 1)
	golangci-lint run --build-tags tentacle ./...

test:
	go test -race ./internal/config ./internal/logging ./internal/auth ./internal/imapproto ./internal/pop3proto ./internal/sieve ./internal/imapsieve ./internal/extprograms ./internal/delivery ./internal/admin ./cmd/shardpostctl ./internal/migrate ./internal/mutf7 ./internal/memstore ./internal/quota ./internal/provision ./internal/fts ./internal/fts/census ./internal/postings ./internal/telemetry ./internal/prototrace ./internal/inflate ./internal/jobs ./internal/archive ./internal/jmap ./internal/sharenotice ./internal/mimepart ./internal/mailmeta ./internal/model ./internal/attcache ./internal/sortedindex ./internal/backfill ./internal/watchhub ./internal/sendqueue ./internal/metrics ./internal/bench ./internal/calmail ./cmd/shardpost-load

# Python programs, in the runtime base image with the same venv as the
# image (programs/requirements.txt, hash-pinned).
test-programs:
	docker run --rm --platform linux/amd64 -e PYTHONDONTWRITEBYTECODE=1 -v $(CURDIR)/programs:/programs:ro \
		quay.io/centos/centos:stream9 sh -c 'dnf -q -y install python3 >/dev/null && python3 -m venv /tmp/venv \
		&& /tmp/venv/bin/pip -q --disable-pip-version-check install --require-hashes --no-deps --only-binary=:all: -r /programs/requirements.txt \
		&& cd /programs && /tmp/venv/bin/python -m unittest discover -p "test_*.py"'

# quota_flag.py against a throwaway OpenLDAP (mail schema,
# SASL EXTERNAL, the proposed provider ACL).
test-programs-ldap:
	./hack/quota-flag-ldap-test.sh

# contrib/ucm-cert-renew: separate Go module and image (not part of ShardPost).
UCM_RENEW_DIR   := contrib/ucm-cert-renew
UCM_RENEW_IMAGE ?= ucm-cert-renew
UCM_RENEW_TAG   ?= 0.1.1

contrib-ucm-renew-test:
	cd $(UCM_RENEW_DIR) && go test -race ./...

contrib-ucm-renew-lint: lint-image
	docker run --rm --platform linux/amd64 --user $$(id -u):$$(id -g) \
		-v $(CURDIR):/src -v shardpost-lint-cache:/cache -w /src/$(UCM_RENEW_DIR) \
		$(LINT_IMAGE) run --config /src/.golangci.yml ./...

contrib-ucm-renew-build:
	docker build --platform linux/amd64 -t $(UCM_RENEW_IMAGE):$(UCM_RENEW_TAG) $(UCM_RENEW_DIR)

# Writes test mail; only for an explicitly selected isolated static-auth cluster.
test-static-cluster:
	CONTEXT=$(CONTEXT) hack/test.sh

# Full test suite including the librados packages, in the lint image. The
# cephstore tests that need a cluster run against a throwaway single-node
# cluster that hack/ceph-test-cluster.sh starts inside the container. The
# packages that use the cluster then run a second time with the store's
# own namespaces in a system pool (ceph.system_pool), on pools of their
# own: the store first (its tests initialize the system pool), then the
# server.
#
# The race detector needs a real amd64 kernel. Under emulation on an arm64
# host it can end every test binary at the start with exit code 0, so that
# go test reports ok and has tested nothing. The probe catches that; there,
# run it with RACE= and the race detector with make test on the host.
RACE ?= -race
RACE_PROBE = go test $(RACE) -v -count=1 ./internal/mutf7 | grep -q "^--- PASS" || { echo "no test ran: no race detector here, use RACE="; exit 1; }

test-docker: lint-image
	docker run --rm --platform linux/amd64 --user $$(id -u):$$(id -g) \
		-v $(CURDIR):/src -v shardpost-lint-cache:/cache -w /src --entrypoint sh \
		$(LINT_IMAGE) hack/ceph-test-cluster.sh sh -c '$(RACE_PROBE); go test $(RACE) -tags tentacle ./... && \
		export SHARDPOST_TEST_CEPH_INDEX_POOL=$$SHARDPOST_TEST_CEPH_SYS_INDEX_POOL SHARDPOST_TEST_CEPH_SYSTEM_POOL=$$SHARDPOST_TEST_CEPH_SYS_POOL && \
		go test $(RACE) -tags tentacle -count=1 ./internal/cephstore/ && go test $(RACE) -tags tentacle -count=1 ./cmd/shardpost/'
