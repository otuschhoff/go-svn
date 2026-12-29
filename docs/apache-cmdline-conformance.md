# Apache Subversion `1.15.0` `cmdline` Conformance & Runtime Telemetry

`go-svn` runs Apache Subversion `1.15.0`'s official Python `cmdline` test suites
(`subversion/tests/cmdline/*_tests.py`) directly against compiled `gosvn-httpd`
(`HTTPv2` and `HTTPv1`) and `gosvnserve` (`svn://`) binaries via
[`internal/cmdlineharness`](../internal/cmdlineharness/harness.go) and
[`gosvn-cmdline-runner`](../internal/cmdlineharness/cmd/gosvn-cmdline-runner/main.go).

## Running Locally

Assuming Apache Subversion `1.15.0` binaries are installed at `$SVN_PREFIX/bin`
and its `subversion/tests/cmdline` checkout + compiled C helpers are present at
`$CMDLINE_DIR`:

```sh
CGO_ENABLED=0 go build -o /tmp/gosvn-httpd ./cmd/gosvn-httpd
CGO_ENABLED=0 go build -o /tmp/gosvn-cmdline-runner ./internal/cmdlineharness/cmd/gosvn-cmdline-runner

/tmp/gosvn-cmdline-runner \
  --mode=httpd \
  --server-bin=/tmp/gosvn-httpd \
  --cmdline-dir="$CMDLINE_DIR" \
  --work-dir=/tmp/gosvn-cmdline-work \
  --svn-bin="$SVN_PREFIX/bin" \
  --svn-tag=1.15.0 \
  --summary-file=/tmp/cmdline-summary.md
```

Omit `--suites` to run all **50** verified HTTP/WebDAV RA suites (`gosvn-httpd`,
`1,755` tests per mode across `HTTPv2` and `HTTPv1`) or all **46** verified
`svn://` RA suites (`gosvnserve`, `1,727` tests per mode across `-c 5` and
`-c 0`), or pass a space/comma-separated
list (for example `--suites="dav_tests.py mod_dav_svn_tests.py mod_authz_svn_tests.py redirect_tests.py"`).

To run the `svn://` suite locally against `gosvnserve`:

```sh
CGO_ENABLED=0 go build -o /tmp/gosvnserve ./cmd/gosvnserve

/tmp/gosvn-cmdline-runner \
  --mode=svnserve \
  --server-bin=/tmp/gosvnserve \
  --cmdline-dir="$CMDLINE_DIR" \
  --work-dir=/tmp/gosvnserve-cmdline-work \
  --threaded \
  --compression=5 \
  --svn-bin="$SVN_PREFIX/bin" \
  --svn-tag=1.15.0 \
  --summary-file=/tmp/cmdline-svnserve-summary.md
```

## `davautocheck.sh` Multi-Location Mapping

`cmdlineharness.PrepareHTTPDFixture` reproduces Apache Subversion `1.15.0`
`subversion/tests/cmdline/davautocheck.sh:442-748` without requiring Apache `httpd`:

| `davautocheck.sh` Directive / Mount | `gosvn-httpd` Flag / `--locations` Mapping | Exercised By |
| --- | --- | --- |
| `<Location /svn-test-work/repositories>` + `Require valid-user` | `--require-user` + `--location /svn-test-work/repositories=parent:...` | All 50 HTTP suites |
| `<Location /svn-test-work/local_tmp/{repos,trojan}>` (`SVNPath`) | `--location /svn-test-work/local_tmp/{repos,trojan}=repo:...` | Read-only & Trojan sandboxes |
| `Alias /nodavroot` | `{"Prefix": "/nodavroot", "Mode": "plain"}` | `dav_tests.py` |
| `<Location /ddt-test-work/repositories>` (`DontDoThatConfigFile`) | `{"Prefix": "/ddt-test-work/repositories", "Mode": "user", "DenyRecursiveRoot": true}` | `authz_tests.py` #28 |
| `<Location /authz-test-work/anon>` | `Mode: "anonymous"` | `mod_authz_svn_tests.py` #1 |
| `<Location /authz-test-work/in-repos-authz>` (`^/authz`) | `Mode: "mixed", AuthzFile: "^/authz"` | `mod_authz_svn_tests.py` #10–11 |
| `<Location /authz-test-work/mixed>` (`Satisfy Any`) | `Mode: "mixed"` | `mod_authz_svn_tests.py` #2 |
| `<Location /authz-test-work/mixed-noauthwhenanon>` | `Mode: "no-auth-when-anonymous"` | `mod_authz_svn_tests.py` #3 (`XFAIL`) |
| `<Location /authz-test-work/authn>` | `Mode: "user"` | `mod_authz_svn_tests.py` #4 |
| `<Location /authz-test-work/authn-anonoff>` | `Mode: "anonymous-off"` | `mod_authz_svn_tests.py` #5 |
| `<Location /authz-test-work/authn-lcuser>` | `Mode: "user", Lowercase: true` | `mod_authz_svn_tests.py` #6 |
| `<Location /authz-test-work/authn-group>` (`AuthGroupFile`) | `Mode: "group", Group: "random"` | `mod_authz_svn_tests.py` #7 |
| `<Location /authz-test-work/sallrany>` (`RequireAny` + `ALLOW`) | `Mode: "any", Header: "ALLOW", Value: "1"` | `mod_authz_svn_tests.py` #8 |
| `<Location /authz-test-work/sallrall>` (`RequireAll` + `ALLOW`) | `Mode: "all", Header: "ALLOW", Value: "1"` | `mod_authz_svn_tests.py` #9 |
| `RedirectMatch permanent .../REDIRECT-PERM-(.*)$` | `Redirects` `Status: 301` | `redirect_tests.py` #2–7 |
| `RedirectMatch .../REDIRECT-TEMP-(.*)$` | `Redirects` `Status: 302` | `redirect_tests.py` #1 |

## Special Cases & Upstream Nuances

1. **Why `--require-user` is mandatory on `/svn-test-work/repositories`:**
   `davautocheck.sh:607` sets `Require valid-user` on the primary repository
   parent. Without `--require-user`, `sbox.build()`'s initial `svn co` succeeds
   anonymously and never caches `jrandom`'s credentials in the sandbox config dir,
   causing subsequent credential-dependent tests (`lock_tests.py` #3, #12, etc.)
   to fail with `E215004` and `basic_tests.py` #50 (`basic_auth_test`) to `XPASS`.
2. **Why `authz`-mutating suites require `--parallel-instances=0` (not merely omitting `--parallel`):**
   `svntest/sandbox.py:180` checks `if svntest.main.options.parallel == 0:` before
   restoring `svn-test-work/authz`. In `svntest/main.py`, `options.parallel`
   defaults to `None` (`None == 0` evaluates to `False` in Python!), and
   `mod_authz_svn_tests.py:1134` defines a module variable `serial_only = True`
   without passing `serial_only=True` to `svntest.main.run_tests(test_list)`.
   Passing `--parallel-instances=0` explicitly sets `options.parallel = 0` so
   `mod_authz_svn_tests.py` #11 recovers `svn-test-work/authz` after test #10
   moves it into a working copy. `cmdlineharness.Execute` also resets
   `svn-test-work/authz` before and after every `IsSerialAuthzSuite` run.
3. **Why `--httpd-version=2.4.62` is required for HTTP/DAV suites:**
   `svntest/main.py:1738` calls `options.httpd_version.split('.')` inside
   `is_httpd_authz_provider_enabled()` (`@SkipUnless` on `mod_authz_svn_tests.py`
   #8–9 `sallrany`/`sallrall`).
4. **All five standalone C test helpers (`svntest/main.py:186-190`):**
   [`.github/actions/build-svn-cmdline-helpers/action.yml`](../.github/actions/build-svn-cmdline-helpers/action.yml)
   compiles `entries-dump`, `lock-helper` (used by `lock_tests.py` #53 expiry
   tests), `atomic-ra-revprop-change`, `wc-lock-tester`, and
   `wc-incomplete-tester` (used by `commit_tests.py` #63, `update_tests.py` #73,
   `copy_tests.py` #111, and `diff_tests.py` #86–87).
5. **Exact `1.15.0` wire diagnostics & `SVNAdvertiseV2Protocol Off` semantics:**
   - `repos/reporter.go` (`validateRoot`) emits `libsvn_repos/reporter.c`'s exact
     `E160005` messages (`Target path '<path>' does not exist` and
     `Cannot replace a directory from within`), asserted by `update_tests.py` #50
     and `diff_tests.py` #89.
   - `server/dav/write.go` matches `mod_dav_svn.c:98` and `version.c:285`:
     `--disable-v2` (`SVNAdvertiseV2Protocol Off`) omits HTTPv2 headers from
     `OPTIONS` discovery while keeping direct HTTPv2 endpoints (`/!svn/me`,
     `/!svn/txr/`) operational for raw wire tests such as `mod_dav_svn_tests.py` #8.
6. **`bcrypt` `htpasswd` entries (avoiding CodeQL `go/weak-sensitive-data-hashing`):**
   `PrepareHTTPDFixture` hashes the five `davautocheck.sh` test accounts with
   `bcrypt.GenerateFromPassword(..., bcrypt.MinCost)` (`$2a$`) rather than
   unsalted `{SHA}` (`crypto/sha1`), avoiding CodeQL `CWE-328`/`CWE-916`
   findings while remaining natively supported by `gosvn-httpd`'s
   `userdb.HTPasswdFile`.
7. **HTTPv1 skelta `update-report` switched-target path mapping (`switch_tests.py` #5 & #6):**
   Under `--disable-v2` (`SVNAdvertiseV2Protocol Off`) or `SVNAllowBulkUpdates Off`,
   `ra_serf` requests skelta `update-report` responses (`send-all` omitted) and
   fetches modified files from each item's `<D:checked-in>` version resource URL.
   Matching `mod_dav_svn/reports/update.c` (`1.15.0` lines 164–235, 431–434,
   787–806, 977–984), `server/dav/update.go`:
   - Resolves `<S:entry linkpath="...">` paths relative to `<S:update-target>`
     (`path.Join(ed.target, i.Text)`), matching `libsvn_repos/reporter.c`'s
     two-entry anchor + target protocol (`SetPath("")` for the anchor revision
     followed by `LinkPath("")` for the switched operand) so updating a switched
     file or directory operand maps the operand — never the anchor root — to
     `linkpath`.
   - Walks ancestor prefixes cleanly to `""` so nested descendants inside a
     switched directory or root link inherit its `linkpath` without `"."`
     truncation.
   - Omits `<D:checked-in>` on the root `<S:open-directory>` whenever
     `<S:update-target>` is non-empty.
8. **`svnserveautocheck.sh` Parity & `E160037` Pre-Lock Token Diagnostic (`lock_tests.py` #43):**
   - `cmdlineharness.PrepareSVNServeFixture` mirrors `svnserveautocheck.sh:172-186`
     (`-d --foreground -r <cmdlineDir> --listen-host --listen-port --pid-file --log-file`,
     plus `-T` threaded mode and `-c` `0`/`5` compression matrix in CI) and
     resets `svn-test-work/authz` before and after every `IsSerialAuthzSuite`
     execution.
   - `server/svnproto/lock.go` (`lockOpError`) preserves `svn.ErrFSBadLockToken`
     (`E160037` / `W160037`: `lock token URI '...' has bad scheme; expected 'opaquelocktoken'`)
     during `lock` and `lock-many` (tested by `lock_tests.py` #43
     `lock_invalid_token`), rewriting `ErrFSBadLockToken` to `ErrFSNoSuchLock`
     (`E160040`) solely during `unlock` and `unlock-many` (`lock_tests.py` #32
     `unlock_wrong_token`).

## Complete 62-Suite Upstream Partition (`1.15.0`)

Apache Subversion `1.15.0` ships **62** `*_tests.py` files under
`subversion/tests/cmdline/`, partitioned exhaustively and disjointly by
`internal/cmdlineharness` (`TestUpstreamApache1150SuitePartitionIsCompleteAndDisjoint`):

| Partition | Suites | Tests / Mode | Exercised By |
| :--- | ---: | ---: | :--- |
| **HTTP/WebDAV-only suites** (`dav_tests.py`, `mod_dav_svn_tests.py`, `mod_authz_svn_tests.py`, `redirect_tests.py`) | **4** | `28` | `DefaultHTTPDSuites()` (`HTTPv2` + `HTTPv1`) & `conformance.yml` smoke |
| **Protocol-agnostic RA suites** (`basic`, `commit`, `update`, `lock`, `prop`, `log`, `copy`, `stat`, `diff`, `switch`, `*authz*`, `iprop`, `merge*`, `blame`, `externals`, `svnmucc`, `svnsync`, `svnrdump`, `relocate`, `depth`, `move`, `special`, `store_pristine`, `checkout`, `export`, `import`, `cat`, `info`, `history`, `merge_tree_conflict`, `tree_conflict`, `resolve`, `revert`, `trans`, `autoprop`, `changelist`, `patch`, `pegrev_parse`, `input_validation`, `schedule`) | **46** | `1,727` | Both `DefaultHTTPDSuites()` (`50` total = `1,755` tests/mode) and `DefaultSVNServeSuites()` (`46` total = `1,727` tests/mode, `-c 5` + `-c 0`) |
| **Local/admin/offline WC-only suites** (`LocalOnlyUpstreamSuites()`: `entries`, `getopt`, `shelf`, `shelf2`, `svnadmin`, `svnauthz`, `svndumpfilter`, `svnfsfs`, `svnlook`, `svnversion`, `upgrade`, `wc`) | **12** | — | Offline CLI/FSFS/WC utilities that never contact an RA server |
| **Total upstream `1.15.0` `cmdline` inventory** | **62** | **`6,964` RA test runs / CI dispatch** | `2 × 1,755` (`gosvn-httpd`) + `2 × 1,727` (`gosvnserve`) |

## Runtime, Latency & Throughput Telemetry

Every `gosvn-cmdline-runner` invocation records per-suite wall-clock runtime,
average `ms/test`, and `tests/s` throughput, printing a plain-text summary table
to stdout and appending a Markdown report to `--summary-file`
(`$GITHUB_STEP_SUMMARY` in [`.github/workflows/apache-cmdline.yml`](../.github/workflows/apache-cmdline.yml)
and [`.github/workflows/conformance.yml`](../.github/workflows/conformance.yml)).
