# AGENTS.md — AI Agent Guide for `go-svn`

This file defines the repository rules, engineering standards, and verification
commands for AI coding and review agents working on `github.com/otuschhoff/go-svn`.

## Project Overview

`go-svn` is a pure-Go (`CGO_ENABLED=0`) Apache Subversion implementation
(embeddable libraries + standalone binaries: `gosvn`, `gosvnadmin`, `gosvnsync`,
`gosvnserve`, `gosvn-httpd`). Wire and on-disk compatibility with Apache
Subversion (FSFS, WC-NG, `svn://`, HTTP/WebDAV HTTPv2) is mandatory.

See [DESIGN.md](DESIGN.md), [CONTRIBUTING.md](CONTRIBUTING.md),
[docs/ci-pipeline.md](docs/ci-pipeline.md), and [docs/build-tags.md](docs/build-tags.md)
for full context.

## Architecture & Layer Isolation

Respect the package dependency hierarchy enforced by `depguard` in
[`.golangci.yml`](.golangci.yml):

```text
svn (L0) -> delta -> fs -> repos / ra / radav / rasvn / wc / server -> client -> cmd
```

- Keep runtime dependencies minimal and pure Go (`CGO_ENABLED=0`).
- Do not add `go.mod` dependencies when the standard library suffices.
- Preserve optional build tags (`gosvn_no_modernc`, `gosvn_no_ssh`).

## Core Engineering Standards

Apply these standards to all generated, refactored, and reviewed code:

1. **Code quality & maintainability:**
   - Keep control flow direct and readable with early returns (respect `gocognit` <= 15 and `nestif` <= 4).
   - **Avoid small single-use helper functions with little or no value add** that fragment local reasoning or obscure control flow. Extract a helper only when it eliminates meaningful duplication, isolates a real invariant/boundary, or materially clarifies complex logic.
   - **Eliminate code duplication** where shared logic represents a single source of truth.
   - **Replace magic numbers and strings** with descriptive named constants (buffer sizes, protocol tokens, limits, cache costs, timeouts).
2. **Error handling & proactive panic safety:**
   - **Handle all panics gracefully or proactively:** guard nil pointers/interfaces, slice/index bounds, negative/oversized untrusted lengths (e.g. wire/FSFS/delta frames), integer conversion/truncation overflows, and nil map writes before they can panic. Never panic on malformed external, wire, or on-disk input.
   - Follow the **three-tier low-allocation error policy** in [CONTRIBUTING.md](CONTRIBUTING.md):
     1. *Zero allocs:* Pass internal `go-svn/*` errors, `ctx.Err()`, `io.EOF`, and caller-supplied `io.Reader`/`io.Writer`/`delta.Editor` errors through directly. Use package-level `errors.New` sentinels or bare `svn.Code` instead of static `fmt.Errorf("...")`.
     2. *One alloc, lazy formatting:* Use `svn.NewError(code, msg)` or `svn.Wrap(code, msg, err)` for SVN domain errors with detail.
     3. *External boundaries:* Use `fmt.Errorf("<op>: %w", err)` only at real OS, network, SQL, compression, or third-party boundaries with dynamic context.
   - Never introduce custom `fmt.Formatter` (`%+v`) error wrappers. Always check write/close errors on mutable handles.
3. **Formatting & syntax:**
   - Conform to [`.golangci.yml`](.golangci.yml) (`gofumpt`, `gci` import grouping: stdlib -> 3rd-party -> `github.com/otuschhoff` -> `github.com/otuschhoff/go-svn`) and [`.editorconfig`](.editorconfig).
   - Use modern Go 1.26 idioms (`slices`, `maps`, `strings.SplitSeq`/`Cut`, `clear`, `t.Context()`, `math/rand/v2`).
4. **Heap memory allocations & performance:**
   - Stream large payloads via `io.Reader`/`io.Writer` and `delta.Editor`; avoid buffering whole files in memory.
   - Avoid avoidable heap allocations in hot paths (parsers, decoders, FSFS/delta/wire loops): prefer `strings.Cut`/`SplitSeq`, preallocated slices/maps, and reused scratch buffers.
5. **Scalability & concurrency (coalescing, caching, queueing, pooling):**
   - Look for opportunities to coalesce duplicate concurrent work (e.g. `singleflight` / `flightlru`), bound caches with explicit cost constants, bound queues/workers, and pool hot buffers/readers with `sync.Pool`.
   - When returning slices containing pointers to a `sync.Pool`, clear the full backing capacity (`clear(s[:cap(s)])`) before resetting length to prevent memory retention.
   - Every goroutine must have a clear exit path tied to `ctx.Done()` or explicit shutdown.
6. **Context control:**
   - Propagate `context.Context` as the first parameter across I/O, repository, cache-load, and server operations.
   - Check `ctx.Err()` in long-running loops and recursive traversals; enforce timeouts and clean up resources deterministically (close file handles before `os.RemoveAll` for Windows compatibility).
7. **Security:**
   - Enforce strict bounds on untrusted wire/on-disk sizes before allocating memory.
   - Canonicalize and validate repository/working-copy paths against traversal.
   - Never log or leak credentials, and preserve `store-plaintext-passwords = ask` semantics.

## Toolchain & Verification Commands

- **Go toolchain policy:** Newest patch of one minor below latest stable Go (`1.26.x` while `1.27` is latest).
- Always verify changes before finishing:

```sh
# Auto-format (gofumpt + gci)
make fmt

# Format check, pure-Go build (CGO_ENABLED=0), go vet, and unit tests
make check

# Race detector (requires CGO_ENABLED=1)
make race

# PR-matching diff lint against origin/main
make lint-pr

# Build-tag verification
CGO_ENABLED=0 go build -tags gosvn_no_modernc ./...
CGO_ENABLED=0 go build -tags gosvn_no_ssh ./...
```

For targeted iteration, run `CGO_ENABLED=1 go test -race ./<pkg>` and
`CGO_ENABLED=0 golangci-lint run --new-from-rev=origin/main ./<pkg>`.

## Pull Request Rules

- **PR-only `main` (including maintainers/owner):** All changes to `main` — including maintainer changes and post-merge follow-up cleanups — must go through a pull request from a topic branch with green required CI checks and resolved review threads. Never push commits directly to `main`, in the interest of consistency, full CI/review visibility, and avoiding leaving other contributors with a broken or unexpected `main` state.
- Follow [`.github/PULL_REQUEST_TEMPLATE.md`](.github/PULL_REQUEST_TEMPLATE.md) and open with a concrete `## Objective`.
- Keep PRs scoped to a single objective and preferably **under 100 touched files** (GitHub's patch API caps diffs at ~300 files, breaking diff-only lint).
- Use Conventional Commits with package scopes (e.g. `fix(fsfs): ...`, `perf(repos): ...`).
