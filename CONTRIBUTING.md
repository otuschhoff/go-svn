# Contributing to go-svn

Thank you for your interest in contributing to `go-svn`. All contributors are expected to follow our [Code of Conduct](CODE_OF_CONDUCT.md). To report a security vulnerability privately, see [SECURITY.md](SECURITY.md) — do not open public issues or pull requests for security reports.

## Prerequisites

- **Go toolchain**: Use the newest patch release of one minor Go version below the latest stable Go release (for example, the newest `1.26.x` patch while Go `1.27` is current). This keeps development, CI, and releases on a freshly patched toolchain while preserving compatibility with the preceding minor release. When a newer Go minor becomes stable, update `go.mod`, CI workflows, and this policy together.
- **Optional for integration tests**: Apache Subversion (`svn`, `svnadmin`, `svnserve`) and Apache HTTP Server with `mod_dav_svn` (preconfigured in [`.devcontainer/devcontainer.json`](.devcontainer/devcontainer.json)).
- **Optional for full linting**: `staticcheck`, `govulncheck`, and `golangci-lint` (v2) — run `make tools` to install the exact CI-pinned versions.
- **AI coding agents**: See [AGENTS.md](AGENTS.md) and [llms.txt](llms.txt) for concise agent-oriented guidelines and package maps.

## Development Workflow

1. Fork the repository and create a topic branch from `main`.
2. Make focused, well-tested changes that preserve wire and on-disk compatibility with Apache Subversion.
3. Run the local verification checks before opening a pull request (see [docs/ci-pipeline.md](docs/ci-pipeline.md) and [docs/build-tags.md](docs/build-tags.md) for full CI and build-tag details):

```sh
# Install CI-pinned lint and vulnerability tools (one-time)
make tools

# Auto-format (gofmt + gofumpt + gci)
make fmt

# Format check, pure-Go build, go vet, and unit tests
make check

# Race detector (requires cgo)
make race

# Static analysis and vulnerability scan matching PR CI (diffs against origin/main)
make lint-pr

# Single-commit diff lint (diffs against HEAD~1)
make lint

# Build with optional feature-exclusion tags
CGO_ENABLED=0 go build -tags gosvn_no_modernc ./...
CGO_ENABLED=0 go build -tags gosvn_no_ssh ./...
```

For periodic deep offline audits (including custom `nilaway` nil-flow analysis), run `make lint-report`, which uses [`.golangci-report.yml`](.golangci-report.yml).

For dead-code audits, CI runs `deadcode -test -tags=integration ./...`. Because `go-svn` provides embeddable public Go libraries as well as standalone binaries, treat exported functions in public packages flagged by `deadcode -test` as test-coverage gaps rather than candidates for breaking removal.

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

- **Dependencies:** Keep runtime dependencies minimal and pure Go (`CGO_ENABLED=0`). Before adding a new `go.mod` dependency, justify why the standard library is insufficient and verify it is pure Go, has a minimal transitive tree, and uses an Apache-2.0-compatible license.
- **Layer isolation:** Respect the package dependency hierarchy enforced by `depguard` in [`.golangci.yml`](.golangci.yml) (`svn` → `delta` → `fs` → `repos` / `ra` / `wc` / `server` → `client`; see [DESIGN.md](DESIGN.md)).
- **Code quality & maintainability:** Eliminate real code duplication, replace magic numbers and strings with named constants, and avoid small single-use helper functions with little or no value add that fragment control flow.
- **Proactive panic safety:** Guard nil pointers/interfaces, slice/index bounds, negative or oversized untrusted wire/on-disk lengths, and integer overflows before they can panic. Never panic on malformed external input.
- **Streaming, allocations & concurrency:** Accept `context.Context` on I/O, repository, and cache-load operations and check `ctx.Err()` in long loops/recursions; stream large payloads via `io.Reader`/`io.Writer` and `delta.Editor`; minimize hot-path heap allocations (`strings.Cut`/`SplitSeq`, scratch reuse, `sync.Pool` with full-cap `clear`); coalesce duplicate concurrent work (`singleflight`/`flightlru`) and bound caches/queues where appropriate.
- **Formatting & linters:** Follow [`.golangci.yml`](.golangci.yml) (`gofumpt`, `gci`, `errorlint`, `wrapcheck`, etc.) and [`.editorconfig`](.editorconfig).
- **Apache SVN references:** When citing Apache Subversion behavior, include the version and source path (e.g. `Apache Subversion 1.15.0 subversion/libsvn_repos/fs-wrap.c`).

### Error Handling

Our goal is clean, idiomatic Go errors with minimal heap overhead and accurate Subversion diagnostics. Follow this three-tier hierarchy:

1. **Zero allocations (hot paths, expected errors, and internal propagation):**
   - **Pass through directly:** Return errors from other `go-svn` packages (`svn`, `fs`, `wc`, `ra`, `repos`, `delta`, etc.), `ctx.Err()`, `io.EOF`, and caller-supplied `io.Reader`/`io.Writer`/`delta.Editor` callbacks directly when adding no new context.
   - **Prefer sentinels and bare `svn.Code` over static `fmt.Errorf`:** Never use `fmt.Errorf("static message")` with no format verbs. Use package-level `var errX = errors.New("...")` sentinels (especially in parsers, decoders, and hot loops) or return a bare `svn.Code` (e.g. `svn.ErrFSNotFound`).
2. **One allocation, lazy formatting (SVN domain errors with detail):**
   - When a failure maps to an Apache Subversion error code and needs a custom message or wrapped cause, prefer `svn.NewError(code, msg)` or `svn.Wrap(code, msg, err)` over `fmt.Errorf("%w: ...", svn.ErrCode)`. `svn.Error` preserves wire/CLI messages, avoids eager string formatting when callers only check `errors.Is`/`svn.ErrorCode`, and exposes causes via `Unwrap()`.
3. **Standard `fmt.Errorf("<operation>: %w", err)` (real external boundaries):**
   - Use standard `fmt.Errorf` with `%w` when crossing OS, filesystem, network, SQL, compression, or third-party boundaries where dynamic context (paths, offsets, keys) genuinely helps diagnose failures.

Additional rules:

- **Never swallow errors silently:** Match errors with `errors.Is`/`errors.As`, and always check write/close errors on mutable handles.
- **Avoid custom `fmt.Formatter` (`%+v`) error wrappers:** Production paths (`slog`, CLI output, and DAV/`svn://` encoders) use `.Error()` / `%v`, not `%+v`. Do not introduce wrapper types that only hide context behind `%+v` or exist solely to satisfy `wrapcheck`.
- **Linter alignment:** [`.golangci.yml`](.golangci.yml) configures `wrapcheck` to ignore internal `github.com/otuschhoff/go-svn/*` packages, `.Err()`, streaming `io`/`bufio` helpers, and pass-through editor/I/O interfaces so clean pass-through code needs no boilerplate wrappers or `//nolint:wrapcheck` comments.

## Pull Requests

- **PR-only `main` (including maintainers/owner):** All changes to `main` — including maintainer changes and post-merge follow-up cleanups — must go through a pull request from a topic branch with green required CI checks and resolved review threads. Direct pushes to `main` are disabled by repository ruleset in the interest of consistency, full CI/review visibility, and avoiding leaving other contributors with a broken or unexpected `main` state.
- **Start with the objective:** Every pull request must open with a clear statement of the objective it is trying to achieve. It can be as short or as detailed as appropriate, as long as reviewers can verify the code changes against that stated objective. Examples include:
  - **Bug fix / Correctness:** resolving defects, edge cases, race conditions, or data-integrity issues.
  - **Feature:** adding new Subversion commands, protocol capabilities, or library APIs.
  - **Compatibility / Interop:** matching Apache Subversion wire protocols (`svn://`, DAV/HTTPv2), on-disk formats (FSFS, WC-NG), CLI output, or exit codes.
  - **Maintainability:** structural improvements and clearer separation of responsibilities.
  - **Code quality:** eliminating duplication, improving naming, formatting/syntax, replacing magic numbers or strings, and avoiding trivial single-use wrappers that obscure control flow.
  - **Testability:** making behavior easier to isolate, test, and verify deterministically.
  - **Performance:** reducing CPU usage, RSS, heap allocations, GC pressure, or adding targeted caching/pooling.
  - **Scalability:** improving concurrency, request coalescing, caching, or bounded queueing.
  - **Modernization:** adopting current Go language and standard-library idioms.
  - **Security:** hardening input validation, boundaries, auth, or dependency posture.
  - **Cleaner lifecycle:** better `context.Context` propagation, cancellation, timeouts, and resource cleanup.
  - **Portability / Cross-platform:** Linux, macOS, Windows, `js/wasm` / `wasip1`, or `gosvn_no_*` build-tag support.
  - **Observability & Diagnostics:** clearer structured logging (`slog`), actionable error messages, or troubleshooting signals.
  - **Documentation & Tooling:** improving docs, runnable examples, CI reliability, or contributor workflows.
- **Scope & size:** Keep pull requests scoped to a single objective, preferably below 100 touched files and 500 changed lines. Split larger refactors or cleanups into independently verifiable stages. (GitHub's patch API caps diff retrieval at ~300 files, which causes diff-only lint automation to fall back to full-tree scans; staying well below 100 files keeps CI and review reliable.)
- **Titles & commits:** Use Conventional Commits with package scopes where helpful (e.g. `fix(wc): ...`, `refactor(delta): ...`).
- **Public API changes:** Because `go-svn` is also an embeddable Go library (see [docs/embedding.md](docs/embedding.md)), explicitly call out any exported API additions or breaking changes.
- **Tests & docs:** Include tests that would fail without your change, verify `make check` passes, and update `README.md`, `docs/`, and `CHANGELOG.md` for user- or embedder-facing changes.

## License

By contributing to `go-svn`, you agree that your contributions will be licensed under the [Apache License 2.0](LICENSE).
