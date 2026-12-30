VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.version=$(VERSION)
IMAGE     ?= shadowlane:demo
ARCH      ?= $(shell go env GOARCH)
# Release settings. RELEASE_VERSION has no leading v: it is the image tag and
# the chart version. RELEASE_OUTPUT is a `docker buildx build --output` value.
RELEASE_VERSION ?= 0.0.0-dev
RELEASE_IMAGE   ?= ghcr.io/ruslanpylypiuk/llm-shadow-lane
RELEASE_OUTPUT  ?= type=oci,dest=dist/image.oci.tar
PLATFORMS       ?= linux/amd64,linux/arm64
GOVULNCHECK_VERSION ?= v1.11.0
TEST_PG   := shadowlane-testpg
TEST_DB   := postgres://postgres@127.0.0.1:55432/postgres

.PHONY: build build-linux image test test-db-up test-db-down lint helm-lint check \
        demo demo-down demo-local demo-cpu chaos bench goldens infra-check dist release-image vuln image-scan

build: ## Build bin/shadowlane for this machine
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/shadowlane ./cmd/shadowlane

build-linux: ## Build the static Linux binary the image copies
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags '$(LDFLAGS)' -o bin/shadowlane-linux-$(ARCH) ./cmd/shadowlane

image: build-linux ## Build the container image
	docker build --build-arg TARGETARCH=$(ARCH) -t $(IMAGE) .

dist: ## Release files in dist/: both Linux binaries and the packaged chart
	mkdir -p dist
	$(MAKE) build-linux ARCH=amd64 VERSION=v$(RELEASE_VERSION)
	$(MAKE) build-linux ARCH=arm64 VERSION=v$(RELEASE_VERSION)
	cp bin/shadowlane-linux-amd64 bin/shadowlane-linux-arm64 dist/
	helm package charts/shadowlane --version $(RELEASE_VERSION) --app-version $(RELEASE_VERSION) --destination dist

# Attestations need a builder with the docker-container driver, or the
# containerd image store.
release-image: dist ## The multi-arch image with an SBOM and provenance attached
	docker buildx build --platform $(PLATFORMS) --sbom=true --provenance=mode=max \
	  --tag $(RELEASE_IMAGE):$(RELEASE_VERSION) \
	  --label org.opencontainers.image.source=https://github.com/ruslanpylypiuk/LLM-Shadow-Lane \
	  --label org.opencontainers.image.version=$(RELEASE_VERSION) \
	  --label org.opencontainers.image.licenses=Apache-2.0 \
	  --output '$(RELEASE_OUTPUT)' --metadata-file dist/image-metadata.json .

test-db-up: ## Start a throwaway PostgreSQL for the integration tests
	@docker inspect $(TEST_PG) >/dev/null 2>&1 || \
	  docker run -d --name $(TEST_PG) -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1:55432:5432 postgres:17-alpine >/dev/null
	@until docker exec $(TEST_PG) pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; do sleep 1; done

test-db-down:
	-docker rm -f $(TEST_PG)

test: test-db-up ## Unit and integration tests with the race detector
	SHADOWLANE_TEST_DATABASE_URL='$(TEST_DB)' go test -race -count=1 ./...

lint:
	golangci-lint run ./...

helm-lint:
	helm lint charts/shadowlane -f charts/shadowlane/values-demo.yaml
	helm template shadowlane charts/shadowlane -f charts/shadowlane/values-demo.yaml >/dev/null

vuln: ## Known vulnerabilities in the Go code that the code can reach
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

image-scan: image ## Known vulnerabilities in the image, high and critical fail (needs grype)
	grype $(IMAGE) --fail-on high

check: lint helm-lint test ## What CI runs on every change, without the builds and the scans

demo: image ## The full pipeline on a dedicated kind cluster
	IMAGE=$(IMAGE) hack/demo-kind.sh

demo-down: ## Remove only the demo cluster; artifacts stay
	kind delete cluster --name shadowlane-demo

demo-local: build ## The same scenario as local processes, PostgreSQL in Docker
	hack/demo-local.sh

demo-cpu: build ## Real models on llama.cpp, two quantizations and a judge; downloads about 5.5 GB once
	hack/demo-cpu.sh

chaos: ## Stop the candidate, then PostgreSQL, under load (needs `make demo` first)
	hack/chaos-kind.sh

bench: build test-db-up ## What the proxy adds to client TTFT, with the fault matrix
	mkdir -p artifacts
	bin/shadowlane bench --database-url '$(TEST_DB)' --json artifacts/bench.json

goldens: ## Regenerate the SciPy reference values for the statistics tests
	uv run --with scipy==1.15.2 tools/gen_stats_goldens.py > internal/eval/testdata/stats_goldens.json

infra-check: ## Format and validate the Terraform module and the Terragrunt example (needs terraform and terragrunt)
	terraform fmt -check -recursive infra
	terraform -chdir=infra/modules/shadowlane-aws init -backend=false -input=false >/dev/null
	terraform -chdir=infra/modules/shadowlane-aws validate
	cd infra/live/example && terragrunt hcl fmt --check && terragrunt hcl validate --log-level error
