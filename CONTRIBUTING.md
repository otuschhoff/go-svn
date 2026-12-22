# Contributing to go-svn

Thank you for your interest in contributing to `go-svn`.

## Prerequisites

- **Go 1.26 or newer** (pure Go, `CGO_ENABLED=0` for normal builds and tests).
- **Optional for integration tests**: Apache Subversion (`svn`, `svnadmin`, `svnserve`) and Apache HTTP Server with `mod_dav_svn`.
- **Optional for full linting**: `staticcheck`, `govulncheck`, and `golangci-lint` (v2).

## Development Workflow

1. Fork the repository and create a topic branch from `main`.
2. Make focused, well-tested changes that preserve wire and on-disk compatibility with Apache Subversion.
3. Run the local verification checks before opening a pull request:

```sh
# Format check, pure-Go build, go vet, and unit tests
make check

# Race detector (requires cgo)
make race

# Static analysis and vulnerability scan
make lint

# Build without modernc.org/sqlite default driver
CGO_ENABLED=0 go build -tags gosvn_no_modernc ./...
```

### Integration Tests & Fuzzing

If you modify wire protocols, FSFS storage, working-copy behavior, or servers, run the relevant extended suites:

```sh
# Integration tests (requires Apache svn/svnserve/mod_dav_svn)
make integration

# Quick local fuzz pass across all targets
FUZZTIME=10s make fuzz

# Benchmarks
make benchmark
```

## Coding Guidelines

- Keep runtime dependencies minimal and pure Go (`CGO_ENABLED=0`).
- Accept `context.Context` on I/O and repository operations; stream large payloads via `io.Reader`/`io.Writer` and `delta.Editor` rather than buffering whole files in memory.
- Wrap errors with `%w` and sentinel errors from the `svn` package so callers can use `errors.Is` and `errors.As`.
- Follow the formatting and linter rules in [`.golangci.yml`](.golangci.yml) (`gofumpt`, `gci`, `errorlint`, `wrapcheck`, etc.).
- When citing Apache Subversion behavior, include the version and source reference (e.g. `Apache Subversion 1.15.0 subversion/libsvn_repos/fs-wrap.c`).

## Pull Requests

- Keep pull requests scoped to a single feature, bug fix, or refactor.
- Keep pull-request diffs small enough to remain well below GitHub's 300-file patch limit. GitHub limits the patch API used by the configured diff-only lint and review automation, so a patch spanning more than 300 files can trigger fallback to a full-tree lint or prevent lint from comparing the PR correctly. Splitting repository-wide cleanup into focused PRs is preferred because this has historically been the least disruptive way to separate lint-only changes, behavior fixes, tests, and refactors for review.
- Include tests that would fail without your change, and verify `make check` passes.
- Document user-facing or embedder-facing changes in `README.md`, `docs/`, and `CHANGELOG.md`.

## License

By contributing to `go-svn`, you agree that your contributions will be licensed under the [Apache License 2.0](LICENSE).
