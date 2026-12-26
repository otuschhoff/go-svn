# CI and Security Pipeline

The repository pipeline validates a change at several levels. GitHub Actions runs
build, test, race, lint, integration, vulnerability, and cross-platform checks.
GitHub CodeQL runs separately to analyze Go control flow and report security
findings.

![CI and security pipeline](./ci-pipeline.svg)

## Triggers

- **PR-only `main` (enforced via `Protect main` ruleset):** Direct pushes to `main` are blocked for everyone, including repository owners/admins (no bypass actors). Every change — including maintainer edits and post-merge cleanups — must merge through a pull request with all required status checks green and all review threads resolved, ensuring consistency and preventing other contributors from encountering a broken or unexpected `main` state.
- Pull requests and pushes to `main` run the normal build and test jobs.
- Pushes to `main` run the full scheduled-style static analysis set.
- Scheduled runs execute the 14 configured fuzz targets.
- CodeQL runs via GitHub's managed Default setup (configured in repository Code
  Security settings, without a custom workflow file) for pushes, pull requests,
  and scheduled scans.

## Test Jobs

| Job | Purpose |
| --- | --- |
| Pure Go | Build and test on Linux, macOS, and Windows with `CGO_ENABLED=0` (with a Linux coverage total written to `$GITHUB_STEP_SUMMARY`); also verify selected compile/tag combinations. |
| Race detector | Run the full unit suite with the race detector on Linux and cgo enabled. |
| Static analysis | Check formatting (`gofmt`, `gofumpt`, `gci`), `go.mod`/`go.sum` integrity, GoReleaser configuration, GitHub Actions workflows (`actionlint`), `go vet`, `staticcheck`, and diff-based `golangci-lint`. |
| Vulnerability scan | Run `govulncheck` across the module. |
| Cross-compile | Build on Linux for `windows/arm64`. |
| Integration | Install Apache Subversion and `mod_dav_svn`, then run the server integration harness. |
| Fuzz | Run 14 scheduled fuzz targets for 10 minutes per target and upload `**/testdata/fuzz/**` crashers on failure. |
| CodeQL | Analyze Go code for supported security and data-flow findings. |
| OpenSSF Scorecard | Weekly supply-chain posture scan uploaded to GitHub Code Scanning. |

## Build Tags and SQLite Backends

See [build-tags.md](./build-tags.md) for the complete build-tag registry.

SQLite coverage in CI has three relevant configurations:

| Configuration | CI coverage | Effect |
| --- | --- | --- |
| Default `modernc.org/sqlite` | Linux, macOS, and Windows Pure Go jobs | Registers the pure-Go SQLite driver for WC-NG and rep-cache databases. |
| `gosvn_no_modernc` | Every Pure Go OS job: build all packages; targeted RA rep-cache tests | Excludes the default SQLite implementation and verifies that no implicit `sqlite` driver is registered. |
| Custom `database/sql` SQLite driver | Unit tests | Tests custom rep-cache and working-copy driver selection through the repository API; the custom driver is a test adapter, not a separate production dependency. |

The registry distinguishes tags that are implemented in source from proposed
feature tags that appear in design documents.

## Lint Behavior

The Static analysis job runs these checks:

1. `gofmt` formatting verification.
2. `go mod verify` and `go mod tidy -diff`.
3. GoReleaser configuration validation.
4. `go vet ./...`.
5. `staticcheck ./...` at the repository-pinned version.
6. `golangci-lint`:
   - Pull requests and pushes run diff-only lint with `only-new-issues: true`.
   - Scheduled and manual runs compare against the previous commit (`HEAD~1`).
7. `golangci-lint fmt --diff` (`gofumpt` + `gci` import grouping).

A separate offline configuration ([`.golangci-report.yml`](../.golangci-report.yml),
run via `make lint-report`) is maintained for periodic heavyweight audits
(including custom `nilaway` nil-flow analysis) and is not part of PR CI.

A lightweight non-blocking workflow ([`.github/workflows/pr-check.yml`](../.github/workflows/pr-check.yml))
also checks pull requests for a filled-in `## Objective` section and warns when
touched files exceed the preferred `< 100` limit.

Diff-only lint depends on GitHub providing the pull-request patch. GitHub limits
the patch API to about 300 changed files. When a patch exceeds that limit,
patch retrieval can fail and tooling can fall back to full-tree lint, so focused
pull requests are required for reliable PR lint. Keep pull requests preferably
below 100 touched files.

## Go Toolchain Policy

CI uses the newest patch release of one minor Go release below the latest stable
release for normal build and test work. Tooling jobs may use a latest stable
toolchain when they are not used to certify compatibility.

When Go releases a newer stable minor, update:

- `go.mod` if the project minimum or language/toolchain floor changes.
- Setup-Go versions in CI and release workflows.
- This document and the release/development prerequisites.
