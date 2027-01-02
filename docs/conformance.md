# Apache Subversion Conformance & Deviations

This document tracks `go-svn`'s compatibility against active Apache Subversion
releases from the last 5 years, catalogs intentional and known deviations, and
defines the reproducible methodology used to verify conformance and performance.

For recorded test runs and benchmark baselines by version, see
[Conformance & Performance Results](conformance-results.md).

## Target Apache Subversion Versions

Apache Subversion releases over the last 5 years span two minor lines:

| Apache SVN Line | Release Window | Primary Formats | CI / Verification Coverage |
| --- | --- | --- | --- |
| **1.14.x (LTS)** (`1.14.0`–`1.14.5`) | 2020–present | FSFS formats 1–8, WC-NG format 31 | Default Ubuntu/Debian `apt` packages in [ci.yml](../.github/workflows/ci.yml) and [testdata/docker/Dockerfile](../testdata/docker/Dockerfile) |
| **1.15.x (Current)** (`1.15.0`) | Current | FSFS formats 1–8, WC-NG format 31 & 32 (pristines-on-demand) | Nightly & manual [conformance.yml](../.github/workflows/conformance.yml) built from official Apache release tarballs |

## Compatibility Matrix

| Area | Status vs. Apache SVN 1.14.x / 1.15.x | Notes |
| --- | --- | --- |
| **FSFS storage** | Conformant (formats 1–8 read, 6–8 write) | Sharding, packing, L2P/P2L indexes, `rep-cache.db`, dump/load v2 & v3, `svnadmin verify` clean |
| **WC-NG working copies** | Conformant for format 31 R/W; format 32 read & upgrade | Interoperable with official `svn` on the same working copy; format 32 write (pristines-on-demand) is not yet implemented |
| **`file://` (`ra/ralocal`)** | Conformant | Direct FSFS access, hooks, and path-based authz |
| **`svn://` & `svn+ssh://` (`rasvn` / `gosvnserve`)** | Conformant (CRAM-MD5 & ANONYMOUS) | Wire-level differential tests pass against `svnserve 1.15.0`; pure-Go SSH built in; Cyrus SASL not supported |
| **`http(s)://` (`radav` / `gosvn-httpd`)** | Conformant (HTTPv2 commits; HTTPv1 shared reads) | Interoperates with Apache `mod_dav_svn` and `mod_authz_svn`; `SVNAutoversioning` not supported |
| **Replication (`svnsync` / `gosvnsync`)** | Conformant | Dump-equal differential tests pass against Apache `svnsync` across local and upstream `svnsync_tests_data` fixtures |
| **Authorization (`server/authz`)** | Conformant | `mod_authz_svn`-compatible rule evaluation, groups, aliases, globs, and `^/` in-repo authz files |
| **CLI (`gosvn`)** | High parity on core workflows | `--xml` & `--incremental` match `svn 1.15.0` layout; `^/` relative targets, keywords, peg revisions, mergeinfo, reintegrate, replaced-copy diffs |

## Deviations & Unsupported Features

### 1. Intentional Omissions

| Feature | Apache SVN Behavior | `go-svn` Behavior | Rationale |
| --- | --- | --- | --- |
| **BDB & FSX backends** | Optional legacy (BDB) and experimental (FSX) storage engines | FSFS only (`fs/fsfs`) | BDB is deprecated upstream and FSX is experimental; FSFS is the universal production backend. |
| **Cyrus SASL (`use-sasl = true`)** | SASL plugin framework on `svn://` | Explicitly rejected with `SVN_ERR_BAD_CONFIG_VALUE`; supports CRAM-MD5, ANONYMOUS, and `svn+ssh://` | Pure-Go (`CGO_ENABLED=0`) build avoids libsasl2 C bindings. |
| **OS platform keyrings** | `[auth] password-stores` (`keychain`, `gnome-keyring`, `kwallet`, `wincrypt`) | Not used; supports CLI credentials, `--password-from-stdin`, prompts, SSH agent, and explicit plaintext cache | Pure-Go portability without OS-specific C/D-Bus keyring bindings. |
| **Apache `httpd` autoversioning (`SVNAutoversioning On`)** | Allows generic WebDAV clients (macOS Finder, Windows WebDAV, cadaver) to mount a repository as a network drive and issue plain `PUT`/`MKCOL`/`DELETE`/`MOVE` directly against public URLs; `mod_dav_svn` automatically creates, populates, and commits a new revision per HTTP write request. | Not supported (`gosvn-httpd` requires standard Subversion DeltaV HTTPv1/HTTPv2 `POST`/`MKACTIVITY` → `PUT`/`PROPPATCH` → `MERGE` commit sequences). | Subversion clients always use DeltaV transactions; omitting autoversioning avoids implicit single-file commit churn and keeps write-path locking/authz semantics strictly aligned with SVN clients. |
| **WC-NG format 32 write mode** | `svn checkout --store-pristine=no` (pristines-on-demand, introduced in SVN 1.15) | Format 32 is supported read-only and via `upgrade`; writable checkouts use format 31 | Format 31 remains fully interoperable with both SVN 1.14.x and 1.15.x. |
| **Auxiliary lookup/filter CLIs** | Standalone `svnlook`, `svndumpfilter`, `svnrdump` binaries | Ships `gosvn`, `gosvnadmin`, `gosvnsync`, `gosvnserve`, `gosvn-httpd`; `svnlook`/`svnrdump` inspection and replay primitives are Go library APIs in `repos` and `ra` | Covers full client, server, replication, and `svnadmin` operations while keeping auxiliary filter tools as embeddable Go APIs. |

### 2. Intentional Security & Resource Hardening Deviations

`go-svn` intentionally applies stricter bounds and HTTP hardening than stock
Apache Subversion defaults:

- **Raw `GET`/`HEAD` security & RFC 9110 §9.3.2 `Vary` headers in `server/dav`:**
  - `gosvn-httpd` emits `Content-Security-Policy: sandbox` and
    `X-Content-Type-Options: nosniff` on non-SVN raw file `GET`/`HEAD`
    responses to prevent stored-XSS execution when repositories are browsed
    directly in a web browser; stock Apache `mod_dav_svn` does not send these
    headers by default.
  - On `HEAD` requests for compressible `text/*` files, `gosvn-httpd` preserves
    `Vary: Accept-Encoding` to match `GET` per RFC 9110 §9.3.2 (preventing HTTP
    intermediaries from conflating gzip and identity cache keys), whereas
    Apache `mod_dav` returns `DONE` on `r->header_only` before `mod_deflate`'s
    body output filter runs and therefore omits `Vary: Accept-Encoding` on
    `HEAD`. `TestApacheDAV` explicitly asserts both invariants on `gosvn-httpd`
    before comparing the remaining headers verbatim against Apache `httpd`.
- **Explicit memory & disk bounds:** Bounded WebDAV XML request/metadata
  decoding (`16 MiB` control/REPORT, `1 MiB` PROPFIND/PROPPATCH), `rasvn`
  wire responses (`128 MiB`), `repos` report spill (`256 MiB`), `repos.Load`
  incremental dump record growth (`256 MiB` cap), `svn/skel` node count
  (`1,000,000`), `svn/hashfile` record/byte caps, and `os.Root` symlink
  containment during `client.Export`.

### 3. Known Edge-Case Parity Gaps

Differential testing against Apache Subversion `1.15.0` has identified a small
set of remaining CLI edge cases:

- **`diff`:** A small subset of complex local kind-change copy/replacement + property/ancestry flag combinations can differ from `svn 1.15.0` header formatting (note that on a file replaced by a copied directory, `gosvn` succeeds where Apache `svn 1.15.0` errors with `E145001`).
- **`merge`:** When a subtree already has a revision that the merge root lacks, `svn 1.15.0` can apply that revision to the subtree again and report a conflict; `gosvn` skips it.
- **`merge --depth`:** `svn 1.15.0` can record a shallow merge as complete although it left out deeper changes, so that later merges skip them; `gosvn` records non-inheritable mergeinfo on the immediate directory. Directories added by a shallow merge are plain additions, not copies, because a copy would commit children that the working copy does not have.
- **`merge` output:** The summary counts a tree conflict that `--accept` could not resolve as remaining (`svn`: already resolved). A dry run over several ranges takes the earlier ranges into account. An automatic merge accepts an explicit `--depth=infinity`, which is the default.
- **`merge` of properties:** A merged `svn:executable` change sets the executable bit at once, also without a text change.
- **`mergeinfo`:** Mergeinfo on subtrees of a renamed target can differ by one revision in rare multi-rename histories.
- **Interactive conflict resolution:** `gosvn resolve` supports line-oriented
  interactive menus (`p`, `df`, `e`, `m`, `r`, `mc`, `tc`, `mf`, `tf`, `base`,
  `q`, `s`) for text, property, and tree conflicts; some advanced multi-option
  tree-conflict resolver sub-menus and uncommon legacy CLI flags are not yet
  implemented.

## Reproducible Verification Methodology

### 1. Local Full Conformance Suite (Against Installed Apache SVN)

Install Apache Subversion (`1.14.x` or `1.15.x`, including `svn`, `svnadmin`,
`svnserve`, `svnsync`, and optionally `httpd` + `mod_dav_svn` / `mod_authz_svn`
or Docker):

```sh
# Check reference version
svn --version | head -n 2

# 1. Pure-Go unit tests + race detector + 3-OS uncapped lint
CGO_ENABLED=0 go test -timeout 20m ./...
CGO_ENABLED=1 go test -race -timeout 20m ./...
CGO_ENABLED=0 golangci-lint run --max-issues-per-linter=0 --max-same-issues=0 ./...

# 2. CLI differential parity (gosvn vs reference svn on identical repo copies)
CGO_ENABLED=0 go test -tags integration -v -run '^TestCLIParityWithSVN$' ./cmd/gosvn

# 3. Full cross-implementation conformance & oracle suite (50 packages)
#    Optionally set SVN_SRC=/path/to/subversion-1.15.0 to include upstream svnsync dumps.
CGO_ENABLED=0 go test -tags integration -timeout 20m ./...
```

To test against a **custom or newer Apache SVN build** (e.g. a release
candidate), prepend its `bin/` directory to `PATH` and set
`GOSVN_HTTPD_MODULE_DIR` to its Apache modules directory before running the
commands above.

### 2. Automated CI Conformance Workflow

[.github/workflows/conformance.yml](../.github/workflows/conformance.yml) runs
nightly and on demand (`workflow_dispatch`):

```sh
# Trigger against Apache SVN 1.15.0 (or any newer release version)
gh workflow run conformance.yml -f svn_version=1.15.0
```

It downloads and SHA-512 verifies the official Apache Subversion tarball,
compiles `svn`/`svnadmin`/`svnserve`/`svnsync`/`mod_dav_svn`/`mod_authz_svn`,
caches the prefix, exports `SVN_SRC` for upstream `svnsync_tests_data`, and
runs both `TestCLIParityWithSVN` and the full `-tags integration` suite. When
Docker fallback containers (`GOSVN_DOCKER=1`, `testdata/docker/compose.yaml`)
are used across parallel package test binaries, `servers.StartDockerServers`
publishes `"127.0.0.1:0:<containerPort>"` and resolves kernel-assigned ports
via `docker compose port` so image build latency never introduces a host-port
TOCTOU collision.

### 3. Performance Benchmark Methodology

Run the deterministic core subsystem benchmarks with `-benchmem` and compare
revisions using `benchstat`:

```sh
# Capture a reproducible baseline (increase -count=5 for benchstat comparisons)
CGO_ENABLED=0 go test -run='^$' -bench='.' -benchmem -benchtime=500ms \
  ./delta ./fs/fsfs ./props ./rasvn ./wc ./server/dav ./repos ./mergeinfo \
  | tee bench-current.txt

# Compare two captures
benchstat bench-old.txt bench-current.txt

# Head-to-head CLI comparison against installed Apache svn (file:// and svn://)
# Profiles: small (500 files), medium (5,000 files), large (20,000 files)
python3 scripts/bench-vs-svn.py --profile medium
```

Record new conformance and benchmark baselines in
[docs/conformance-results.md](conformance-results.md) on each release or when
certifying a new Apache Subversion version.
