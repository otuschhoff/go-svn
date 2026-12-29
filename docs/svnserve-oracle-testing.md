# Verifying `gosvnserve` Parity with Apache `svnserve`

`go-svn` verifies `gosvnserve` (`cmd/gosvnserve` + `server/svnproto`) compatibility
with Apache Subversion's `svnserve` (`svn://` and `svn+ssh://`) across three
complementary layers — mirroring the HTTP/WebDAV verification architecture in
[dav-oracle-testing.md](./dav-oracle-testing.md) — while capturing non-flaky
side-by-side runtime, latency, and speedup telemetry.

## 1. Layer A — Binary-Level Dual-Daemon E2E (`cmd/gosvnserve`)

While `server/svnproto/oracle_integration_test.go` exercises `svnproto.Server`
in-process on a `net.Listener`, `cmd/gosvnserve` adds CLI flag validation,
`--config-file` resolution, `-d` daemon / `-X` listen-once / `-i` inetd / `-t`
tunnel (`--tunnel-user`) transports, `--pid-file`, `--log-file`, `-R`
(`--read-only`), `-c` compression clamping, `-T --max-threads` connection
semaphores, `--max-request-size` / `--max-response-size` bounds, and `SIGTERM`
shutdown draining.

### Declarative Config Compiler & Dual Launcher (`internal/testutil/servers/svnserve_daemon.go`)

- **`servers.CompileDualSvnserveConfigs`** compiles a single
  `SvnserveSuiteOptions` into deterministic `passwd` (`[users]`), `authz`, and
  either per-repository `conf/svnserve.conf` or shared `--config-file`
  artifacts, rejecting INI-section/key/newline injection upfront and generating
  paired CLI argument vectors for both Apache `svnserve` and `gosvnserve`.
- **`servers.StartDualSvnserveDaemons`** launches both live daemons on reserved
  loopback ports and attaches a `testutil.ParityPerfTracker`
  (`oracle="apache-svnserve"`, `target="gosvnserve"`).
- **`servers.WriteSvnserveTunnelScript`** generates cross-platform (`#!/bin/sh`
  on Unix, `.cmd` on Windows) `SVN_SSH` wrappers invoking `<bin> -t [--tunnel-user <user>] [-R] -r <root>`
  with forward-slash normalized paths so both APR (`svn`) and `rasvn`
  (`gosvn`, `gosvnsync`) tokenize `SVN_SSH` identically across Linux, macOS,
  and Windows.

### Daemon Conformity Suites (`cmd/gosvnserve/oracle_daemon*_test.go`)

- **Pure-Go daemon wire, modes & integrity suite (`oracle_daemon_test.go`, runs in `make check`):**
  - `TestDaemonWireFramingModesCompressionAndLimits`: exercises `-c 0`
    (uncompressed `svndiff`) vs. `-c 9` (`zlib`) commits/reads,
    `--max-request-size` oversized-frame rejection + post-error daemon health,
    `--max-auth-attempts` CRAM-MD5 throttling, `-R` (`--read-only`) write
    rejection, `-i` (`--inetd`) stdio framing, and `svn+ssh://` `-t --tunnel-user`
    author attribution.
  - `TestDaemonConcurrencySlotsMidCommitShutdownIntegrityAndNativeMirror`:
    verifies `-T --max-threads=1` connection slot queueing and recovery, proves
    that `SIGTERM` arriving mid-commit aborts the open FSFS transaction cleanly
    (`YoungestRev` unchanged and `repos.Verify` clean), verifies live `passwd`
    rotation, and mirrors `basic.dump` end-to-end via pure-Go `rasvn` +
    `svnsync.Mirror`.
- **Live dual-daemon Apache `svnserve` parity suite (`oracle_daemon_integration_test.go`, `-tags integration`):**
  - `TestOracleSvnserveDaemonAuthConfigAndHotReloadParity`: compares multi-repo
    `-r` roots, `CRAM-MD5` auth, `@group` and path-restricted `authz` (including
    partial-read `log -v --xml` redaction), shared `--config-file` + `-R`
    read-only enforcement, and live per-connection `passwd`/`authz` rotation
    without restarting either daemon.
  - `TestOracleSvnserveDaemonFourClientInteropMatrix`: exercises all six client
    binaries (`{Apache svn, svnmucc, svnrdump, svnsync} + {go-svn gosvn, gosvnsync}`)
    against `{Apache svnserve, gosvnserve}` across **both** `svn://` and
    `svn+ssh://`, asserting canonical `svnadmin dump` equivalence and
    `svnadmin verify`.
  - `TestOracleSvnserveDaemonLockHookAndReportParity`: verifies lock acquire,
    `E160035` conflict, `E160039` unlock owner mismatch, `--force` lock
    steal/break, `pre-revprop-change` hook gating, and XML `list`/`blame`/`log`
    parity.

```sh
# Pure-Go daemon suite (no external tools required)
CGO_ENABLED=0 go test -v -run '^TestDaemon' ./cmd/gosvnserve

# Live dual-daemon parity against Apache svnserve + Markdown perf summary
GOSVN_PERF_SUMMARY_FILE=/tmp/svnserve-perf.md \
  CGO_ENABLED=0 go test -tags integration -v -run '^TestOracleSvnserveDaemon' ./cmd/gosvnserve
```

## 2. Layer B — Apache Subversion `1.15.0` `cmdline` Conformance

[`gosvn-cmdline-runner`](../internal/cmdlineharness/cmd/gosvn-cmdline-runner/main.go)
(`--mode=svnserve`) runs Apache Subversion `1.15.0`'s official Python `cmdline`
test suites against `gosvnserve` in [`.github/workflows/apache-cmdline.yml`](../.github/workflows/apache-cmdline.yml),
recording per-suite pass/XFAIL/skip/fail counts, wall-clock duration, `ms/test`,
and `tests/s` to stdout and `$GITHUB_STEP_SUMMARY`. See
[apache-cmdline-conformance.md](./apache-cmdline-conformance.md) for setup and
special cases.

## 3. Layer C — Full-Stack Daemon & Persistent Differential Fuzzing

- **Pure-Go crash/invariant fuzzers (`cmd/gosvnserve/fuzz_test.go`, `server/svnproto/fuzz_test.go`):**
  exercise raw `ra_svn` wire frames, pipelined commands, `CRAM-MD5` /
  `ANONYMOUS` / tunnel handshakes, and `svnserve.conf`/`passwd`/`authz` inputs
  with zero-panic and FSFS-integrity invariants plus `execs/s` and `p50`/`p95`
  latency telemetry.
- **Persistent differential oracle fuzzers (`server/svnproto/fuzz_oracle*_test.go`):**
  replay randomized `ra_svn` read, report, lock, and commit sequences against
  paired `Apache svnserve` and `gosvnserve` instances, comparing status words,
  `svn.Code` diagnostics, capabilities, and canonical repository dumps.

## Special Cases & Protocol Nuances

- **Per-connection config reload (no coalescing delay):** Unlike `gosvn-httpd`'s
  2-second `htpasswd` SHA-256 reloader, both Apache `svnserve` (`serve.c:find_repos`)
  and `gosvnserve` (`server.Locator`) load `svnserve.conf`, `passwd`, and
  `authz` when opening a repository for a new `ra_svn` connection, so rotated
  credentials take effect immediately on the next connection.
- **Stateful `ra_svn` session shutdown vs. HTTP graceful drain:** Because an
  `svn://` TCP connection is a long-lived stateful command loop that blocks on
  client `Read` indefinitely between commands, `svnproto.Server.Shutdown`
  cancels active session contexts and waits (`s.wg.Wait()`) for every active
  session's deferred `AbortEdit` / `session.Close` / `repository.Close` cleanup
  to complete before `gosvnserve` exits, guaranteeing zero partial commits or
  leaked FSFS transactions when `SIGTERM` interrupts an in-flight edit.
- **Cross-platform `SVN_SSH` path tokenization:** Both APR's
  `apr_tokenize_to_argv` and `go-svn`'s `cmdsplit` treat `\` as an escape
  character inside `SVN_SSH`; `servers.WriteSvnserveTunnelScript` normalizes
  Windows script paths to `/` (`filepath.ToSlash`) so `svn+ssh://` interop tests
  run identically on Windows, Linux, and macOS.
- **Sub-millisecond exponential readiness polling & pre-warmed code-signing cache:**
  `servers.BuildGosvnserveBinary` (and `BuildGosvnHTTPDBinary`) executes a
  one-shot `--version` probe during build setup so OS binary verification
  caches (such as macOS `amfid` CDHash hashing on freshly linked Mach-O
  binaries) do not skew `Daemon:Startup` measurements against pre-installed
  Apache binaries, and `waitForTCP` polls with `1ms..25ms` exponential backoff
  rather than a fixed `25ms` sleep floor.
- **Verbatim `svn:author` preservation in `Repository.Dirent`:** Matching
  `svn_repos_stat` (`libsvn_repos/fs-wrap.c`), `repos.Repository.Dirent`
  populates `Dirent.LastAuthor` verbatim from `svn:author` without trimming
  leading/trailing whitespace so `stat`, `get-dir`, and `list --xml` responses
  match `log` and `blame` byte-for-byte on imported repositories whose
  `svn:author` values contain trailing newlines.
- **Verbatim `svn:date` (`cdate`) in `get-dir` vs. canonical `apr_time_t` in `stat` and `list`:**
  In `subversion/svnserve/serve.c:1857-1880`, `get_dir` calls
  `svn_repos_get_committed_info(&created_rev, &cdate, &last_author, ...)` and
  transmits the raw `svn:date` revision property bytes (`cdate`) as a C string
  (`?c`, truncated at the first NUL byte per `marshal.c:write_tuple_cstring_opt`)
  whenever any committed-info field (`created-rev`, `time`, or `last-author`) is
  requested (falling back to `"1970-01-01T00:00:00.000000Z"` when `svn:date` is
  absent or `dirent-fields` is empty). By contrast, both `stat`
  (`serve.c:stat_cmd`, which checks `dirent->time == (time_t)-1`) and `list`
  (`marshal.c:svn_ra_svn__write_dirent`) serialize `apr_time_t` via
  `svn_time_to_cstring` (`svn.FormatDate`), yielding
  `"1970-01-01T00:00:00.000000Z"` when `svn:date` is absent (`dirent->time == 0`)
  while preserving an explicit `"0001-01-01T00:00:00.000000Z"` `svn:date`
  property. `server/svnproto` replicates all three upstream wire paths and caches
  per `CreatedRev`.
