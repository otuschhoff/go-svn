# Verifying `gosvn-httpd` Parity with Apache `httpd` + `mod_dav_svn`

`go-svn` verifies `gosvn-httpd` (`server/dav`) compatibility with Apache
`httpd` + `mod_dav_svn` using five complementary layers:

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
GOSVN_ORACLE_SEEDS=10 go test -tags integration -v -run 'TestOracle|TestFSFSApacheVerifyAndPackInterop' ./server/dav ./server/svnproto ./svnsync ./fs/fsfs
```

## 5. Apache Subversion's Official `cmdline` Suite & Nightly Stress (`.github/workflows/apache-cmdline.yml`)

Manual (`workflow_dispatch`) and daily/weekly scheduled GitHub Actions workflow
with three jobs:
1. `apache-cmdline`: compiles `entries-dump`, `atomic-ra-revprop-change`, and
   `wc-lock-tester`, and runs `subversion/tests/cmdline/*_tests.py` across a
   `disable-v2: [false, true]` (`HTTPv2` + `HTTPv1`) matrix against `gosvn-httpd`.
2. `apache-cmdline-svnserve`: runs the same Apache `cmdline` suites against
   `gosvnserve` (`svn://`).
3. `nightly-oracle-stress`: runs `GOSVN_ORACLE_SEEDS=25` across all differential
   oracle packages plus 20s `FuzzDAVHandler` / `FuzzDAVControlXML` smoke runs.
