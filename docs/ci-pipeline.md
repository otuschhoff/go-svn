# CI and Security Pipeline

The repository pipeline validates a change at several levels. GitHub Actions runs
build, test, race, lint, integration, vulnerability, and cross-platform checks.
GitHub CodeQL runs separately to analyze Go control flow and report security
findings.

![CI and security pipeline](./ci-pipeline.svg)

## Triggers

- **PR-only `main` (enforced via `Protect main` ruleset):** Direct pushes to `main` are blocked for everyone, including repository owners/admins (no bypass actors). Every change — including maintainer edits and post-merge cleanups — must merge through a pull request with all required status checks green and all review threads resolved, ensuring consistency and preventing other contributors from encountering a broken or unexpected `main` state.
- Pull requests and pushes to `main` run the full Pure Go OS matrix, Go 1.27 forward-compatibility leg, race detector, full-tree static analysis, vulnerability scan, cross-compile, and integration harness.
- Scheduled runs execute the 27 configured fuzz targets (kept in lockstep with [`scripts/fuzz-targets.txt`](../scripts/fuzz-targets.txt)), daily Apache SVN 1.15.0 conformance (`conformance.yml`), daily high-seed DAV oracle stress + weekly Apache official `cmdline` test suites (`apache-cmdline.yml`), and weekly OpenSSF Scorecard (`scorecard.yml`).
- CodeQL runs via GitHub's managed Default setup (configured in repository Code
  Security settings with the `extended` / `security-extended` query suite, without
  a custom workflow file) for Go, GitHub Actions, and Python on pushes, pull
  requests, and scheduled scans.

## Test Jobs

| Job | Purpose |
| --- | --- |
| Pure Go (`pure-go`) | Build and test with `-shuffle=on` on Linux, macOS, and Windows with `CGO_ENABLED=0` (with Linux total coverage and PR changed-file function coverage written to `$GITHUB_STEP_SUMMARY`); also verify `gosvn_no_modernc` and `gosvn_no_ssh` build tags. |
| Pure Go forward-compat (`go-next`) | Run `go test -shuffle=on` on Linux with the latest stable Go minor (`1.27.x`) to catch forward-compatibility regressions early while `1.26.x` remains the certified floor. |
| Race detector (`race`) | Run the full unit suite with `-race -shuffle=on -count=1` on Linux with `CGO_ENABLED=1`. |
| Static analysis (`lint`) | Check `go.mod`/`go.sum` integrity (`go mod verify`, `go mod tidy -diff`), GoReleaser configuration (exact pinned version), GitHub Actions workflows (`actionlint`), reachability (`deadcode -test -tags=integration`), formatting (`golangci-lint fmt --diff`), and full-tree `golangci-lint --build-tags=integration` across Linux/macOS/Windows. Compiled tool binaries in `~/go/bin` are cached by OS, arch, Go minor, and pinned tool versions. |
| Vulnerability scan (`vulnerability-scan`) | Run cached `govulncheck ./...` on the latest stable Go minor (`1.27.x`). |
| Cross-compile (`cross-compile`) | Build on Linux for `windows/arm64` (`./...`) and `js/wasm` (`-tags gosvn_no_modernc ./fs/fsfs`). |
| Integration (`integration`) | Install Apache Subversion and `mod_dav_svn`, then run the server integration harness, DAV and `svnserve` oracle + persistent differential wire/mutation fuzz seed suites (`./server/dav`, `./server/svnproto`), and binary-level `gosvn-httpd` / `gosvnserve` oracle suites (`./cmd/gosvn-httpd`, `./cmd/gosvnserve`) with `-count=1` (PR/push) or the full integration suite (scheduled/manual). |
| Fuzz (`fuzz`) | Run all 27 scheduled fuzz targets from [`scripts/fuzz-targets.txt`](../scripts/fuzz-targets.txt) (including full-stack `FuzzHTTPDDaemonWire` / `FuzzHTTPDConfigAndAuthFiles` in `./cmd/gosvn-httpd` and `FuzzSVNServeDaemonWire` / `FuzzSVNServeConfigAndAuthFiles` in `./cmd/gosvnserve` + `FuzzSVNProtoWire` / `FuzzSVNProtoCommands` in `./server/svnproto`, which also log `execs/s` and `p50`/`p95` handler latency) for 10 minutes per target and upload `**/testdata/fuzz/**` crashers on failure. |
| Benchmarks (`benchmark.yml`) | Weekly baseline and PR-label (`benchmark`) hot-path benchmark runs (`./delta ./fs/fsfs ./rasvn ./wc`) summarized with cached `benchstat` (comparing PR `HEAD` against `origin/$BASE_REF`). |
| Conformance (`conformance.yml`) | Daily/manual build of Apache Subversion (`1.15.0` default, cached by version) from official SHA-512-verified tarball + full differential parity and integration suite with `-count=1`. |
| Apache cmdline (`apache-cmdline.yml`) | Weekly parity run of Apache Subversion's official Python `cmdline` test suite against `gosvn-httpd` (HTTPv2 and HTTPv1) and `gosvnserve`, plus daily high-seed DAV oracle stress (`GOSVN_ORACLE_SEEDS=25`). Uses the local composite action [`.github/actions/build-svn-cmdline-helpers`](../.github/actions/build-svn-cmdline-helpers/action.yml) to cache the sparse checkout and compiled C helpers. |
| Release (`release.yml`) | Privilege-separated release pipeline: `release-dry-run` (`contents: read`) runs `goreleaser release --snapshot --clean --skip=sign` on PRs touching `.goreleaser.yml`, `cmd/**`, or `release.yml`; `release` (tag-only `v*`) publishes pure-Go cross-compiled archives (`-trimpath` + `mod_timestamp`), Syft SBOMs, keyless Sigstore Cosign signatures (`checksums.txt.sigstore.json`), SLSA build provenance (`actions/attest-build-provenance`), and SPDX SBOM attestations (`actions/attest-sbom`). |
| Weekly NilAway Audit (`nilaway-audit.yml`) | Non-blocking weekly Monday run of the custom `golangci-lint` binary built from [`.custom-gcl.yml`](../.custom-gcl.yml) (`go.uber.org/nilaway` plugin) against [`.golangci-report.yml`](../.golangci-report.yml), summarizing counts to `$GITHUB_STEP_SUMMARY` and uploading a 30-day report artifact. |
| CodeQL | Analyze Go, GitHub Actions, and Python code with the `extended` (`security-extended`) query suite. |
| OpenSSF Scorecard (`scorecard.yml`) | Weekly supply-chain posture scan uploaded to GitHub Code Scanning. |
| PR Guardrails (`pr-check.yml`) | Non-blocking PR check verifying a filled-in `## Objective`, preferred `< 100` touched files, and flagging recently hardened/optimized files for extra review care. |
| Dependabot Auto-Merge (`dependabot-auto-merge.yml`) | Enables GitHub auto-merge (`--auto --squash`) for `dependabot[bot]` minor/patch PRs (never semver-major), without checking out PR code; `Protect main` branch protection enforces that all required CI checks pass before merging. |
| Copilot Auto-Review (`copilot-auto-review.yml`) | Requests Copilot code review for allowlisted external contributor PRs via `pull_request_target` without checking out untrusted PR code (`permissions: {}`). |

## Build Tags and SQLite Backends

See [build-tags.md](./build-tags.md) for the complete build-tag registry.

SQLite coverage in CI has three relevant configurations:

| Configuration | CI coverage | Effect |
| --- | --- | --- |
| Default `modernc.org/sqlite` | Linux, macOS, and Windows Pure Go jobs | Registers the pure-Go SQLite driver for WC-NG and rep-cache databases. |
| `gosvn_no_modernc` | Every Pure Go OS job + `js/wasm` cross-compile | Excludes the default SQLite implementation and verifies that no implicit `sqlite` driver is registered. |
| Custom `database/sql` SQLite driver | Unit tests | Tests custom rep-cache and working-copy driver selection through the repository API; the custom driver is a test adapter, not a separate production dependency. |

The registry distinguishes tags that are implemented in source from proposed
feature tags that appear in design documents.

## Lint Behavior

The Static analysis job runs these checks:

1. `go mod verify` and `go mod tidy -diff`.
2. GoReleaser configuration validation (`goreleaser check`).
3. GitHub Actions workflow validation (`actionlint`).
4. Whole-program dead-code check (`deadcode -test -tags=integration ./...`).
5. `golangci-lint fmt --diff` (`gofumpt` + `gci` import grouping).
6. Full-tree `golangci-lint run --build-tags=integration --max-issues-per-linter=0 --max-same-issues=0 ./...` across `GOOS=linux`, `GOOS=darwin`, and `GOOS=windows` (including `govet`, `staticcheck`, `gosec`, `depguard`, `prealloc`, `perfsprint`, `contextcheck`, and all allowlisted linters in [`.golangci.yml`](../.golangci.yml)).

A separate offline configuration ([`.golangci-report.yml`](../.golangci-report.yml),
run via `make lint-report`) is maintained for periodic heavyweight audits
(including custom `nilaway` nil-flow analysis) and is not part of PR CI.

## CI Policy Conformity Tests & Special Cases

Automated conformity tests in [`internal/cipolicy/policy_test.go`](../internal/cipolicy/policy_test.go)
run as part of `make check` (`go test ./...`) and fail CI if any of these
invariants regress:

- **SHA-pinned Actions:** Every external `uses:` reference in `.github/workflows/*.yml`, `.github/actions/*/action.yml`, and `.github/copilot-setup-steps.yml` must be pinned to a full 40-hex-character commit SHA with a `# v...` comment.
- **Least-privilege permissions & checkout hygiene:** Every workflow declares top-level `permissions:` and every `actions/checkout` step sets `persist-credentials: false` so `GITHUB_TOKEN` is never left in `.git/config`.
- **Explicit job timeouts:** Every job in every workflow declares `timeout-minutes` to prevent hung runs from consuming the 6-hour default runner limit.
- **Tool version lockstep:** `GOLANGCI_LINT_VERSION`, `GOVULNCHECK_VERSION`, `ACTIONLINT_VERSION`, `DEADCODE_VERSION`, `BENCHSTAT_VERSION`, and exact-pinned `GORELEASER_VERSION` in [`Makefile`](../Makefile) must match the install commands, action versions, and cache keys in `ci.yml`, `benchmark.yml`, and `release.yml`.
- **Full-tree integration lint & Dependabot guard:** `ci.yml` must run full-tree `--build-tags=integration` across all 3 OSes (no `--new-from-rev`), and `dependabot-auto-merge.yml` must enforce `permissions: {}`, `github.actor == 'dependabot[bot]'`, semver-major exclusion, and zero code checkouts.
- **Fuzz matrix lockstep:** [`scripts/fuzz-targets.txt`](../scripts/fuzz-targets.txt) and `.github/workflows/ci.yml`'s `fuzz` matrix must contain the exact same set of `Fuzz*` targets, and every target must exist in its package's `*_test.go` files.
- **GoReleaser completeness, signing, SBOM attestation & privilege separation:** Every `cmd/<name>` binary must be built by [`.goreleaser.yml`](../.goreleaser.yml) with `CGO_ENABLED=0`, `-trimpath`, `mod_timestamp`, SHA-256 `checksum`, keyless Cosign `signs`, and Syft `sboms`; `release.yml` must keep `release-dry-run` strictly read-only, gate `release` to `refs/tags/v*`, and attest SBOMs via `actions/attest-sbom`.
- **Custom NilAway binary lockstep:** [`.custom-gcl.yml`](../.custom-gcl.yml) and `nilaway-audit.yml` must stay in lockstep with `Makefile`'s `GOLANGCI_LINT_VERSION` and cache `./golangci-lint-report` keyed on `hashFiles('.custom-gcl.yml')`.
- **Toolchain patch freshness:** Workflows must use explicit minor wildcards (`1.26.x` / `1.27.x` with `check-latest: true`) rather than `go-version-file: go.mod` (which would install unpatched `1.26.0`).

Notable special cases documented inline in workflows:

- **`svn_private_config.h` shim in `.github/actions/build-svn-cmdline-helpers`:** Apache Subversion's standalone C test helpers (`entries-dump`, `atomic-ra-revprop-change`, `wc-lock-tester`) include `svn_private_config.h`. Writing a minimal 4-macro shim avoids running Subversion's full autoconf `./configure` just to compile three helpers against Ubuntu's `libsvn-dev` headers.
- **`go-next` vs. certified `1.26.x`:** Compatibility jobs certify one minor below latest stable (`1.26.x`), while `go-next`, `vulnerability-scan`, and `fuzz` run on the latest stable minor (`1.27.x`).
- **Windows Defender exclusion & `RUNNER_TEMP` SSD redirection:** The Windows `pure-go` leg excludes runner/temp directories from Defender and redirects `TEMP`/`TMP` to `RUNNER_TEMP` to avoid slow network-attached `C:\` temp I/O.
- **Process-group daemon teardown (`internal/testutil/servers` & `internal/cmdlineharness`):** Apache `httpd -DFOREGROUND` (`mpm_event` / `mpm_worker`) forks child `apache2` worker processes that outlive a bare root-PID `SIGKILL`. Test server harnesses isolate spawned daemons in dedicated process groups (`Setpgid: true` on Unix; Job Objects with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` + `TerminateJobObject` on Windows), send graceful `SIGTERM` to `-pgid`, verify `ESRCH` across the entire process group, and escalate to `SIGKILL` on `-pgid` if any worker outlives the grace window so CI runners never accumulate orphaned `apache2` workers.

## Code Scanning & Scorecard Posture

See [`SECURITY.md`](../SECURITY.md) for full operational security details. Key static-analysis and supply-chain conventions reflected in GitHub Code Scanning:

- **CodeQL (`security-extended` via Default Setup)**: Runs automatically on every PR, push to `main`, and scheduled scan that modifies Go, GitHub Actions, or Python files.
  - **Filesystem path confinement (`go/path-injection`)**: Externally-addressed FSFS transaction resumption (`OpenTxn` in `fs/fsfs/opentxn.go`) and repository/transaction advisory locks (`withRepoLock` in `fs/fsfs/lockfile.go`) confine relative paths under `<repo>/db` via `os.OpenRoot`, blocking symlink escapes inside `db/` while preserving symlinked `<repo>` and `<repo>/db` roots (`readRepoMetaStamps` in `fs/fsfs/open.go` likewise stats repository metadata under `os.OpenRoot(<repo>)`).
  - **Protocol-mandated digests (`go/weak-sensitive-data-hashing`)**: Alerts on `MD5`, `SHA-1`, `CRAM-MD5` (`rasvn`, `server/svnproto`, `server/userdb`), `radav` RFC 7616 HTTP Digest `MD5`, and legacy Apache `htpasswd` `$apr1$`/`{SHA}` verifiers are dismissed as required for wire/on-disk Apache Subversion compatibility; [`SECURITY.md`](../SECURITY.md) documents `bcrypt` (`htpasswd -B`) and TLS/`svn+ssh://` deployment guidance.
- **OpenSSF Scorecard (`scorecard.yml`)**: Four informational/governance checks remain open by design or project stage:
  - `Branch-Protection` (`#45`) & `Code-Review` (`#47`): `Protect main` enforces PR-only merges (0 bypass actors), required CI checks, and resolved review threads; human approver requirements are omitted because GitHub disallows self-approval in a solo-maintainer repository (automated Copilot reviews run as `COMMENTED` with required thread resolution).
  - `SAST` (`#46`): CodeQL Default Setup skips non-code (documentation-only) PRs, so Scorecard's rolling 30-commit window sees `< 30/30` commits with SAST check runs.
  - `CII-Best-Practices` (`#48`): Deferred while `go-svn` remains pre-1.0.

## Go Toolchain Policy

CI uses the newest patch release of one minor Go release below the latest stable
release (`1.26.x`) for compatibility build, test, and release jobs, while
`go-next`, `vulnerability-scan`, and `fuzz` run on the latest stable minor
(`1.27.x`).

When Go releases a newer stable minor, update:

- `go.mod` if the project minimum or language/toolchain floor changes.
- Setup-Go versions and tool cache keys in CI and release workflows.
- This document and the release/development prerequisites.
