GO ?= go
GOFMT ?= gofmt
BASE_REF ?= origin/main
GOLANGCI_LINT_VERSION ?= v2.15.0
STATICCHECK_VERSION ?= v0.8.1
GOVULNCHECK_VERSION ?= v1.7.0
ACTIONLINT_VERSION ?= v1.7.12
DEADCODE_VERSION ?= v0.54.0
BENCHSTAT_VERSION ?= v0.0.0-20261209194708-331cfee220ce
GORELEASER_VERSION ?= v2.20.7

.PHONY: all build check test race test-integration fmt format-check lint lint-pr lint-report golangci-lint vet tools fuzz fuzz-smoke integration benchmark fixtures fixtures-check transcripts

all: check

tools:
	CGO_ENABLED=0 $(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	CGO_ENABLED=0 $(GO) install honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)
	CGO_ENABLED=0 $(GO) install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	CGO_ENABLED=0 $(GO) install github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)
	CGO_ENABLED=0 $(GO) install golang.org/x/tools/cmd/deadcode@$(DEADCODE_VERSION)
	CGO_ENABLED=0 $(GO) install golang.org/x/perf/cmd/benchstat@$(BENCHSTAT_VERSION)

build:
	@packages="$$(CGO_ENABLED=0 $(GO) list ./...)"; \
	if [ -n "$$packages" ]; then CGO_ENABLED=0 $(GO) build $$packages; else echo 'no Go packages to build'; fi

check: format-check build vet test

test:
	@packages="$$(CGO_ENABLED=0 $(GO) list ./...)"; \
	if [ -n "$$packages" ]; then CGO_ENABLED=0 $(GO) test $$packages; else echo 'no Go packages to test'; fi

race:
	@packages="$$(CGO_ENABLED=1 $(GO) list ./...)"; \
	if [ -n "$$packages" ]; then CGO_ENABLED=1 $(GO) test -race -shuffle=on -count=1 $$packages; else echo 'no Go packages to test'; fi

test-integration:
	CGO_ENABLED=1 $(GO) test -tags=integration -race -count=1 ./...

vet:
	@packages="$$(CGO_ENABLED=0 $(GO) list ./...)"; \
	if [ -n "$$packages" ]; then CGO_ENABLED=0 $(GO) vet $$packages; else echo 'no Go packages to vet'; fi

fmt:
	@files="$$(find . -type f -name '*.go' -not -path './.git/*' -print)"; \
	if [ -n "$$files" ]; then printf '%s\n' "$$files" | xargs $(GOFMT) -w; fi
	@if command -v golangci-lint >/dev/null 2>&1; then \
		CGO_ENABLED=0 golangci-lint fmt; \
	fi

format-check:
	@files="$$(find . -type f -name '*.go' -not -path './.git/*' -print)"; \
	if [ -n "$$files" ]; then \
		unformatted="$$(printf '%s\n' "$$files" | xargs $(GOFMT) -l)"; \
		if [ -n "$$unformatted" ]; then printf 'unformatted files:\n%s\n' "$$unformatted"; exit 1; fi; \
	fi
	@if command -v golangci-lint >/dev/null 2>&1; then \
		CGO_ENABLED=0 golangci-lint fmt --diff; \
	fi

lint: vet golangci-lint
	@command -v staticcheck >/dev/null 2>&1 || { echo 'staticcheck is required for make lint (run make tools)'; exit 1; }
	CGO_ENABLED=0 staticcheck ./...
	@command -v govulncheck >/dev/null 2>&1 || { echo 'govulncheck is required for make lint (run make tools)'; exit 1; }
	CGO_ENABLED=0 govulncheck ./...

lint-pr: vet
	@command -v golangci-lint >/dev/null 2>&1 || { echo 'golangci-lint is required for make lint-pr (run make tools)'; exit 1; }
	CGO_ENABLED=0 golangci-lint run --new-from-rev=$(BASE_REF) ./...
	@command -v staticcheck >/dev/null 2>&1 || { echo 'staticcheck is required for make lint-pr (run make tools)'; exit 1; }
	CGO_ENABLED=0 staticcheck ./...
	@command -v govulncheck >/dev/null 2>&1 || { echo 'govulncheck is required for make lint-pr (run make tools)'; exit 1; }
	CGO_ENABLED=0 govulncheck ./...

# Heavyweight offline audit using .golangci-report.yml (includes custom nilaway module).
lint-report:
	@command -v golangci-lint >/dev/null 2>&1 || { echo 'golangci-lint is required for make lint-report (run make tools)'; exit 1; }
	CGO_ENABLED=0 golangci-lint run -c .golangci-report.yml ./...

golangci-lint:
	@command -v golangci-lint >/dev/null 2>&1 || { echo 'golangci-lint is required for make golangci-lint (run make tools)'; exit 1; }
	CGO_ENABLED=0 golangci-lint run --new-from-rev=HEAD~1 ./...

fuzz:
	@while read package target; do \
		echo "fuzz $$package/$$target"; \
		CGO_ENABLED=0 $(GO) test "$$package" -run '^$$' -fuzz="^$$target$$" -fuzztime="$${FUZZTIME:-10s}" || exit 1; \
	done < scripts/fuzz-targets.txt

fuzz-smoke: FUZZTIME := 10s
fuzz-smoke: fuzz

benchmark:
	CGO_ENABLED=0 $(GO) test -run '^$$' -bench . -benchmem ./delta ./fs/fsfs ./rasvn ./wc

integration:
	CGO_ENABLED=0 $(GO) test -tags integration ./...

fixtures:
	./scripts/fixtures/generate.sh

fixtures-check:
	./scripts/fixtures/check.sh

transcripts: fixtures
