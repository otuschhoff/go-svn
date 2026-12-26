# GitHub Copilot Instructions for `go-svn`

Follow [AGENTS.md](../AGENTS.md) and [CONTRIBUTING.md](../CONTRIBUTING.md) for all
code generation, refactoring, and code review in this repository.

## High-Priority Checklist

- **Pure Go & layering:** Default `CGO_ENABLED=0`; respect `depguard` rules in [`.golangci.yml`](../.golangci.yml) (`svn` -> `delta` -> `fs` -> `repos`/`ra`/`wc`/`server` -> `client`).
- **Proactive panic safety:** Guard nil dereferences, slice bounds, untrusted lengths/sizes, and integer overflows before they can panic.
- **3-tier error handling:** Pass internal `go-svn/*`, `ctx.Err()`, `io.EOF`, and streaming I/O errors through directly; use sentinels or `svn.NewError`/`svn.Wrap` (never static `fmt.Errorf` or `%+v` wrapper types); reserve `fmt.Errorf("%w")` for real external boundaries.
- **Code quality & simplicity:** Eliminate real duplication, replace magic numbers/strings with named constants, and avoid small single-use wrapper functions with little or no value add.
- **Performance, concurrency & context:** Minimize heap allocations in hot paths (`strings.Cut`/`SplitSeq`, scratch reuse, `sync.Pool` with full-cap `clear`), coalesce/cache/bound concurrent work where appropriate, and propagate/check `context.Context` across I/O, loops, and cache loads.
- **Security:** Bound all allocations derived from wire/on-disk input, validate paths, and never leak credentials.
- **Formatting & verification:** Run `make fmt`, `make check`, `make race` (or targeted `CGO_ENABLED=1 go test -race ./<pkg>`), and `make lint-pr` before finishing.
- **PRs:** All changes to `main` — including maintainer/owner changes and post-merge cleanups — must go through a pull request (never push directly to `main`); use [PULL_REQUEST_TEMPLATE.md](PULL_REQUEST_TEMPLATE.md) with a clear `## Objective`, resolve review threads, and stay under 100 touched files.
