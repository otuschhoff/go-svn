# Verifying `gosvn-httpd` Parity with Apache `httpd` + `mod_dav_svn`

`go-svn` verifies `gosvn-httpd` (`cmd/gosvn-httpd` + `server/dav`) compatibility
with Apache `httpd` + `mod_dav_svn` across library, full-daemon binary, fuzzing,
and upstream `cmdline` layers, while capturing side-by-side latency and
throughput telemetry.

## 1. Native Go Fuzzing (`server/dav/fuzz_test.go`)

Runs seed corpora on every `make check` and fuzzes continuously on demand
without requiring Apache:

```sh
go test -fuzz=FuzzDAVHandler -fuzztime=30s ./server/dav
go test -fuzz=FuzzDAVControlXML -fuzztime=30s ./server/dav
```

- **`FuzzDAVHandler`**: mutates HTTP methods, paths, `Depth`/`If`/`Destination`/`SVN-Delta-Base`
  headers, and request bodies; asserts zero panics and zero `500 Internal Server Error`s.
- **`FuzzDAVControlXML`**: targets XML/skel control endpoints (`PROPPATCH`,
  `REPORT`, `MERGE`, `LOCK`, `POST`, `PROPFIND`).

## 2. Wire-Level Differential Oracle (`server/dav/oracle_integration_test.go`)

Built with `-tags integration`, `startDualDAV` launches two identical seeded
FSFS repositories — one served by Apache `httpd` + `mod_dav_svn`
(`servers.StartHTTPD`) and one served by `gosvn-httpd` (`dav.Handler`) — and
compares status codes, key DAV/SVN headers, `<D:error>` `errcode` values, and
prefix-agnostic canonicalized XML across:

- **`TestOracleVariantMatrix`**: `OPTIONS`, `GET`, `PROPFIND`, and
  `SVN-Delta-Base` delta `GET` across `HTTPv2` and `HTTPv1`.
- **`TestOracleAllReportsParity`**: `dated-rev-report`, `get-locations`,
  `get-location-segments`, `get-deleted-rev-report`, `mergeinfo-report`,
  `inherited-props-report`, `list-report`, `get-locks-report`, `log-report`,
  and `file-revs-report`.
- **`TestOracleErrorAndAuthzParity`**: Basic auth (`401`), `authz` (`403`),
  missing paths (`404`), and malformed `MERGE`/`REPORT`/`PROPPATCH` (`400`).

## 3. Stateful Write, Lock, Revprop & Authz Oracle (`server/dav/oracle_stateful_integration_test.go`)

- **`TestOracleStatefulWriteAndConflictParity`**: multi-step commits (add,
  modify, UTF-8/spaces, binary, copy, move, propset/propdel) + two-WC stale
  conflict (`E160024`/`E160028`) + normalized `svnadmin dump` comparison.
- **`TestOracleLockLifecycleParity`**: `lock`, `lock --force` (steal),
  `status -u`, and `unlock`.
- **`TestOracleRevpropAndHookParity`**: missing `pre-revprop-change` hook
  rejection and atomic `<V:old-value>` `412 Precondition Failed` parity.
- **`TestOracleAuthzPartialAccessParity`**: partial-access `log -v --xml`
  redaction parity.

## 4. Combinatorial, Multi-User, Concurrent & Semantic Equivalence Testing

All stateful oracle tests share the semantic, order-insensitive comparators and
line-diff diagnostics in `internal/testutil/equiv.go`:

- **`testutil.CanonicalizeDumpStream`**: normalizes volatile `svn:date`
  timestamps, sorts revision/node property keys, and stably sorts independent
  node records within each revision by `(Node-path, Node-action)` while
  preserving exact file payloads, MD5/SHA-1 checksums, and copyfrom ancestry.
- **`testutil.CanonicalizeStatusXML`**: strips volatile lock tokens/dates and
  sorts `<entry>` nodes by path.
- **`testutil.DiffLines`**: emits a capped line-by-line diff on divergence.
- **`internal/testutil/oracle.go`**: shared `ExtractSVNErrorCode`,
  `DumpRepoCanonical`, `AssertEquivalentRepoDumps`, and `CommandTranscript`
  helpers reused across DAV, `svnserve`, and WC-NG interop tests.
- **`davCoverageRecorder`**: records `(method, status)` hits in `startDualDAV`
  and logs endpoint coverage when running with `-v`.
- **`server/dav/stream_fault_test.go`**: verifies truncated fulltext/`svndiff`
  `PUT`s, canceled contexts across `PUT`/`REPORT`/`MERGE`, nested mount
  prefixes (`/nested/a/b/svn`), and `DenyRecursiveRoot` (`mod_dontdothat`).
- **`fs/fsfs/format_matrix_test.go`**: verifies commits, rep-sharing, node/rev
  properties, and reopen persistence across FSFS formats `4`/`6`/`7`/`8` and
  `none`/`zlib`/`lz4` compression.
- **`cmd/gosvn/oracle_wc_interop_integration_test.go`**: bidirectional WC-NG
  (`wc.db`) hand-off tests between `gosvn` and Apache `svn` plus
  `svnadmin verify`.

Tests using these comparators:

- **`TestOraclePairwiseConfigMatrix`**: covers pairwise combinations of
  `HTTPv2`/`HTTPv1`, `BulkUpdates` (`On`/`Off`/`Prefer`), `Auth` (`Anonymous`/`Basic`),
  and `Authz` (`none`/`rw`/`partial`).
- **`TestOracleRandomizedCommandSequences`** & **`TestOracleMultiWCRandomizedSeeds`**:
  deterministic `math/rand/v2` state-machine differential fuzzers across 1–2
  interacting working copies (`add`, `ps`, `pd`, `lock --force`, `unlock --force`,
  `rm`, `cp`, `ci`, `up`), configurable via `GOSVN_ORACLE_SEEDS` (default 3).
- **`TestOracleLargePayloadAndSpecialPathsParity`**: >300 KiB binary payloads
  (exceeding `delta.MaxWindowSize` and `spillbuf.MaxInMemoryBytes`) and
  URL-encoded paths (spaces, `#`, `+`, `&`, UTF-8).
- **`TestOracleMultiUserAndMergeinfoParity`**: two users (`alice` + `bob`)
  with asymmetric authz, branching (`cp`), `merge` (`svn:mergeinfo` +
  `mergeinfo-report`), lock-stealing (`lock --force`), and `ci --no-unlock`.
- **`TestOracleConcurrentCommitAndLockContention`**: concurrent goroutines
  racing commits against both servers, asserting 1 winner and identical loser
  SVN error codes.
- **`server/svnproto/oracle_integration_test.go` (`TestOracleSvnserveParity`)**:
  reuses the same canonical equivalence engine to compare `gosvnserve` (`svn://`)
  against Apache `svnserve`.
- **`server/dav/oracle_tls_integration_test.go` (`TestOracleTLSParity`)**:
  verifies HTTPS (TLS) checkout, commit, status, and canonical dump parity
  against Apache `httpd` + `mod_dav_svn`.
- **`svnsync/oracle_integration_test.go` (`TestOracleSvnsyncParity`)**:
  mirrors `basic.dump` and `mergeinfo.dump` via both `svnsync.Mirror` and
  Apache's `svnsync` CLI, asserting canonical dump equality and `svnadmin verify`.
- **`fs/fsfs/format_interop_integration_test.go` (`TestFSFSApacheVerifyAndPackInterop`)**:
  verifies Apache `svnadmin verify` and `svnadmin pack` interop across FSFS
  formats `4`/`6`/`7`/`8` and `none`/`zlib`/`lz4` compression.
- **Zero-allocation regression guards** (`delta/alloc_test.go`, `svn/path/alloc_test.go`):
  `testing.AllocsPerRun` budgets (`//go:build !race`) enforcing 0 allocs/op on
  hot helpers.

```sh
# Run all differential oracle tests (requires httpd + mod_dav_svn.so or GOSVN_DOCKER=1)
GOSVN_ORACLE_SEEDS=10 go test -tags integration -v -run 'TestOracle|TestFSFSApacheVerifyAndPackInterop' ./cmd/gosvn-httpd ./server/dav ./server/svnproto ./svnsync ./fs/fsfs
```

## 5. Binary-Level Dual-Daemon E2E (`cmd/gosvn-httpd` vs. `httpd` + `mod_dav_svn`)

While `startDualDAV` exercises `dav.Handler` in-process via `httptest.NewServer`,
`gosvn-httpd` adds a full outer daemon layer (`prepareCLI`, `newHTTPServer`,
`basicWithVerifier`, `unauthorizedBodyAdapter`, `--locations` JSON routing,
`redirects`, `fileReloader` hot-reloading, concurrency shedding, and `SIGTERM`
graceful draining). Layer A tests that complete compiled binary end-to-end:

### Declarative Config Compiler & Dual Launcher (`internal/testutil/servers/httpd_locations.go`)

- **`servers.CompileDualDaemonConfigs`** compiles a single `DaemonSuiteOptions`
  into **both** an Apache 2.4 `httpd.conf` (`mod_dav_svn`, `mod_authz_svn`,
  `mod_authn_file`, `mod_authz_groupfile`, `mod_access_compat`, `mod_alias`,
  `mod_dontdothat`, `mod_ssl`) and `gosvn-httpd` CLI flags + `locations.json` +
  `htpasswd` + `groups`.
- **`servers.StartDualHTTPDDaemons`** spawns both live daemons on ephemeral
  loopback ports over HTTP or HTTPS (TLS 1.2+) and attaches a
  `testutil.ParityPerfTracker`.

### Daemon Conformity Suites (`cmd/gosvn-httpd/oracle_daemon*_test.go`)

- **Pure-Go daemon wire & lifecycle suite (`oracle_daemon_test.go`, runs in `make check`):**
  - `TestDaemonWireFramingTLSHTTP2AndLimits`: verifies TLS 1.2+ HTTP/2 ALPN
    negotiation, HTTP/1.1 `Transfer-Encoding: chunked` `POST /!svn/me` + `MERGE`,
    `Expect: 100-continue` `PUT`, `MaxHeaderBytes` (`431`), and
    `--max-request-size` (`413`).
  - `TestDaemonGracefulDrainConcurrencySheddingAndNativeRA`: proves
    `--max-concurrent-requests` sheds excess requests with `503 Service Unavailable`,
    verifies `runServer` leaves `http.Server.BaseContext` unbound so in-flight
    requests complete cleanly during `SIGTERM` shutdown without mid-operation
    `r.Context()` cancellation, and mirrors a repository end-to-end via pure-Go
    `radav` + `svnsync.Mirror`.
- **Live dual-daemon Apache parity suite (`oracle_daemon_integration_test.go`, `-tags integration`):**
  - `TestOracleDaemonMultiLocationAndAuthParity`: compares CLI `<LimitExcept GET PROPFIND OPTIONS REPORT>`,
    all `--locations` modes (`anonymous`, `mixed`, `user`, `anonymous-off`,
    `group`, `any`, `all`, `plain`, `Lowercase`, `^/authz`, `ListParentPath`),
    and `RedirectMatch` `301`/`302`/`307`/`308` rules against live Apache `httpd`.
  - `TestOracleDaemonFourClientInteropMatrix`: exercises all four client drivers
    (`{Apache svn/svnmucc/svnrdump/svnsync, go-svn gosvn/gosvnsync} × {httpd, gosvn-httpd}`)
    across `HTTPv2-TLS` and `HTTPv1-TLS`, asserting canonical dump equivalence
    and `svnadmin verify`.
  - `TestOracleDaemonGenericWebDAVAndHotReloadParity`: verifies `ETag` /
    `If-None-Match` (`304`), `?p=` immutable `Cache-Control`, `X-SVN-VR-Base`
    `svndiff` deltas, RFC 4918 `LOCK` + empty-body `If` lock refresh + `UNLOCK`,
    and live `htpasswd` + `AuthGroupFile` + `authz` rotation without restarting
    either daemon.

### Special Cases & Apache 2.4 Nuances

- **`<LimitExcept GET PROPFIND OPTIONS REPORT>` vs. `--require-user`:** When
  `--password-file` is set without `--require-user`, anonymous read requests
  denied by `authz` are rewritten from `403` to `401 Unauthorized` with a
  matching `401` HTML body (and an empty body for `HEAD`) via `challenge` +
  `unauthorizedBodyAdapter`, matching `davautocheck.sh:605-609`.
- **Apache 2.4 `Satisfy Any` / `Satisfy All`:** `mixed`, `any`, and `all`
  `<Location>` blocks require `mod_access_compat.so` (`access_compat_module`)
  alongside `mod_authz_core.so`; `discoverSuiteHTTPDModules` auto-discovers it
  and skips cleanly when optional modules (such as `mod_dontdothat.so`) are absent.
- **In-repository `^/authz` two-level caching & missing repositories (`CVE-2020-17525`):**
  Unauthenticated requests to `/inrepo/<nonexistent>` challenge with `401`, while
  authenticated requests fail closed with `403 Forbidden` without leaking
  filesystem layout. For existing repositories with a filesystem instance ID
  (FSFS format 7+), `server.LoadAuthzFile` caches parsed `^/` rules in a
  `flightlru` shard keyed by `(repoPath, UUID, instanceID, rev, relPath)`,
  achieving 0 heap allocations and 0 FSFS reads on warm hits with an
  already-resolved revision (while `svn.InvalidRevnum` still resolves `HEAD` via
  `repo.Youngest` / `db/current` and skips revision-root opens, `/authz` content
  reads, and INI parsing), backed by the content-SHA-256 `rulesets` cache when
  `HEAD` advances without modifying the authz file.
- **Hot-reload coalescing interval:** `gosvn-httpd`'s `fileReloader` checks
  `htpasswd` and `AuthGroupFile` SHA-256 digests at most once every `2s`
  (`passwordReloadInterval`); live-rotation tests advance past `2.15s` before
  probing rotated credentials.
- **`dated-rev-report` (`DAV:creationdate` + `svn_time_from_cstring`):**
  Matching `mod_dav_svn/reports/dated-rev.c:64-85` and
  `libsvn_subr/time.c:145-185`, `server/dav` accepts only `DAV:creationdate`
  elements (rejecting `<S:creationdate>` in the `svn:` namespace), parses CDATA
  via zero-allocation `svn.ParseDate` (reading canonical `<usec>` as an
  `apr_int32_t`-bounded integer microsecond count per `svn__strtoul`, legacy
  `OLD_TIMESTAMP_FORMAT` `%06d` `1..6` digits as integer microseconds,
  trailing characters after `Z`, and `:60Z` leap seconds while rejecting
  non-UTC numeric offsets and fractional-less timestamps with
  `400 Bad Request`), and retains the last valid `DAV:creationdate` element
  when multiple are supplied (`TestDatedRevReportConformity`,
  `TestOracleDatedRevReportConformity`). Both `radav` and `rasvn` likewise
  decode wire timestamps via `svn.ParseDate` first with zero heap allocations
  before falling back to `time.RFC3339Nano`.

## 6. Conformance Runtime, Latency & Speedup Telemetry (`internal/testutil/perf.go`)

`testutil.ParityPerfTracker` records concurrency-safe wall-clock latency and
payload throughput for both the oracle (`apache-httpd`) and target
(`gosvn-httpd`) without brittle timing assertions that would flake on shared CI
runners:

- Computes sample count, total runtime, mean, min, nearest-rank `p50`/`p95`,
  max, `ops/s`, `MiB/s`, and `Speedup` (`oracleTotal / targetTotal`, where
  `> 1.00x` means `gosvn-httpd` completed the category faster than Apache `httpd`).
- Renders `-` for unrecorded sides whenever a category or suite records
  target-only or oracle-only measurements (while preserving `0ns` and `0.0`
  for explicitly recorded zero-duration samples), and computes the `**Total**`
  row's aggregate `Speedup` strictly across paired categories so single-side
  lifecycle checks never skew paired latency ratios.
- Logs a compact plain-text table at `t.Cleanup` when running `go test -v`.
- Appends a GitHub-flavored Markdown comparison table whenever
  `GOSVN_PERF_SUMMARY_FILE` is set (for example `GOSVN_PERF_SUMMARY_FILE="$GITHUB_STEP_SUMMARY"`
  in CI):

```sh
GOSVN_PERF_SUMMARY_FILE=/tmp/perf.md go test -tags integration -v ./cmd/gosvn-httpd
```

## 7. Apache Subversion's Official `cmdline` Suite & Nightly Stress (`.github/workflows/apache-cmdline.yml`)

Manual (`workflow_dispatch`) and daily/weekly scheduled GitHub Actions workflow
with three jobs:
1. `apache-cmdline`: compiles `entries-dump`, `atomic-ra-revprop-change`, and
   `wc-lock-tester`, and runs `subversion/tests/cmdline/*_tests.py` across a
   `disable-v2: [false, true]` (`HTTPv2` + `HTTPv1`) matrix against `gosvn-httpd`.
2. `apache-cmdline-svnserve`: runs the same Apache `cmdline` suites against
   `gosvnserve` (`svn://`).
3. `nightly-oracle-stress`: runs `GOSVN_ORACLE_SEEDS=25` across all differential
   oracle packages plus 20s `FuzzDAVHandler` / `FuzzDAVControlXML` smoke runs.
