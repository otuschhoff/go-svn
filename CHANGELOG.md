# Changelog

All notable changes to `go-svn` will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
(currently pre-1.0).

## [Unreleased]

### Added
- `ra.Callbacks.DialContext` opens the TCP connections of `svn://` sessions, so that an application can apply its own network policy to the address it connects to. Nil keeps `net.Dialer`.
- `ra.SanitizeURL`, plus `davxml.UnescapeLocal`, `davxml.ValidPropertyTag`, `davxml.ValidPropertyTagSyntax`, `davxml.MaxPropertyDecoderOutputBytes`, `davxml.MaxPropertyTagRawBytes`, `davxml.MaxPropertyDecoderTagBytes`, `davxml.ErrPropertyXMLTooLarge`, and `davxml.ErrPropertyTagTooLarge` in `radav/davxml` for URL diagnostic secret stripping, bounded `O(1)`-memory streaming, raw (`256 KiB`) and expanded (`2 MiB`) per-tag length capping, and reversible decoding/validation of multiply-qualified and marker-bearing DAV XML property names across all namespaces.

### Fixed
- **DAV & RA security, URL/path confinement & wire parity (`ra`, `radav`, `radav/davxml`, `server/dav`):**
  - Confined `radav` client relative paths and untrusted server update/replay/PROPFIND child entries against cross-origin hrefs, `..`, `.`, `//`, `%2f`, and NUL traversal; validated raw advertised `SVN-Repository-Root` and HTTPv2 DAV stubs before RFC 3986 resolution and anchored stubs to the immutable `OPTIONS` discovery URL; unified repository URL validation across session opening, discovery redirects, `Reparent`, `DoSwitch`, `DoDiff`, `Reporter.LinkPath`, and commit copy sources; rejected bare trailing `?` and `#` delimiters on `file://`/`http://`/`https://` URLs in `ra.Open`; and redacted userinfo/query/fragment/proxy secrets across schemeless inputs, `*url.Error` / joined multi-error chains, and HTTP `Location` relocation diagnostics without eager hot-path redaction overhead.
  - Replaced `davxml.PropertyDecoder`'s 16-pass regex loop with a 64 MiB-bounded `O(N)` streaming reader using collision-free reversible escaping (`:` -> `__svn_esc_c__`, `__svn_esc` -> `__svn_esc_e__`) across UTF-8 prefixes/local names, multi-colon Subversion property names (`foo::bar`, `foo:1bar`, `:lead`, `trail:`), and default namespaces; restored escaped local names across all namespaces in `server/dav` explicit `PROPFIND` requests; aligned client/server DAV XML property-name validation (`ValidPropertyTag`) to accept valid Subversion and Unicode XML names while rejecting unparseable leading non-start characters (`1bad`, `svn:1bad`); guarded `(nil, nil)` `ApplyTextDelta` handlers in no-delta skelta reports; and capped upfront `GetDir` `Dirent` slice preallocation.

## [0.2.4] - 2026-12-25

### Added
- `ralocal.Session.WithPassthroughTxnProps()` for `gosvnserve` `pre-commit` hook transaction-property passthrough, and `fsfs.TxnRoot.FileChecksum` for `O(1)` commit MD5/SHA-1 verification without re-reading `protorev`.
- `wc.Database.CommitTargetsWith` for lazy RA session opening on commit (`#261`) and `wc.Database.SkipsUpdate` for local pre-connect update target skipping (`#268`).

### Changed
- **Performance & allocation reductions across core layers:**
  - `delta.Encoder` coalesces `svndiff` window writes (and `NewSvndiffWriter`'s 4-byte header) into a single `Write` call per window, cutting `svn://` `textdelta-chunk` frames and TCP writes by 3–4×; reused per-`Encoder` scratch buffers and target buffers via `delta.ApplyWindowInto` in `fs/fsfs/repstream.go`.
  - `fs/fsfs`: skipped `os.Stat` on `revFileCache` misses, rewrote logical footer reads to a single stack-backed `pread`, parsed P2L pages directly without an intermediate map, eliminated `strings.Fields` allocations in `PLAIN`/`DELTA` header parsing, deduplicated zero-alloc 4-lane FNV-1a-32x4, and resolved dump MD5/SHA-1/size in a single `NodeRevisionAt` lookup.
  - `repos` & `client`: pooled 4 KiB `reportStream` bufio buffers, hashed APR DJBX33A buckets once per key, skipped empty `source-*` temp files on added files in `ApplyTextDelta`, sliced `GetInheritedProps` ancestors with zero allocations, replaced `N+1` `Database.Info` queries in `diffTree` with a single `WalkInfo` scan, and skipped unused `GetFile` RPCs in `CopyToURL --pin-externals` and `diff --summarize`.
  - `mergeinfo`, `props`, `config`, `server/dav`, `svn`: added one-sided empty fast paths and dropped temporary key-union maps in `mergeinfo`; switched `props.Translate` keyword scanning to SIMD `bytes.IndexByte` with stack keyword buffers and zero-alloc non-matching `$...$` rejection; added zero-alloc `ServerOption` group lookup in `config`; streamed `PROPPATCH`/`LOCK`/`MERGE` XML directly into pooled buffers and cached per-revision authors in `list-report`; computed FNV-1a-32 inline in `svn.Sum`.

### Fixed
- **Subversion 1.15.0 CLI, WC, RA & FSFS parity (`#250`–`#272`):**
  - Lock breaking without a recorded token (`#250`), `radav` merged-log end markers (`#251`) and HTTP error diagnostics (`#253`), `update`/`switch` revision resolution (`#252`), locked/forbidden commit path reporting (`#254`), `svn_io_sleep_for_timestamps` on `wc.Database.Close` (`#255`), update replacement/obstruction tree-conflict reasons (`#256`), breaking hidden moves on `resolve --accept working` and recursive `-R --accept mine-conflict` (`#257`), APR-compatible `ra.Open` / `ra.DialError` diagnostics (`#258`), reverse-proxy `Destination` handling in `server/dav` (`#259`), preserving tree conflicts on double deletes (`#260`), lazy commit connection (`#261`), and interactive `moved-away` conflict resolution (`#262`).
  - FSFS `minfo-cnt`/`minfo-here` maintenance on commit (`#263`), unified diff hunk separation when changes share no context (`#264`), `blame -g` merged-only path display and `-r N:M` parity (`#265`), announcing mergeinfo on merge-added directories (`#266`), absolute WC error paths (`#267`), pre-connect `update` skipping (`#268`), all-target dry-run validation before `delete` (`#269`), unversioned property-command diagnostics (`#270`), rejecting working-copy `merge` sources without `-r`/`-c` (`#271`), and deduplicating changed paths in `log -gv` (`#272`).
  - Fixed atomic multi-property `PROPPATCH` rollback per RFC 4918 §9.2, empty `PROPPATCH`/`MERGE` bodies returning `400` instead of `500`, chunked empty `DELETE` bodies, `PUT` result MD5 verification before mutating transactions, `svnsync` `0-0` mergeinfo trimming and lock retry backoff, `props.Translate` adjacent-`$` keyword expansion (`$$Rev$`, `$foo$Rev$`), case-insensitive `svn:keywords` aliases, `props.Canonicalize(props.Author, ...)`, and legacy date hour/minute/second rollover validation in `svn.ParseDate`.
- **Security, bounds & panic safety:**
  - Closed Windows `DirentIsUnderRoot` path-traversal bypasses (`\evil`, `C:\evil`, `c:/evil`, `C:evil`, UNC `.` segments) in `svn/path`, rejected empty/bare-`~` access entries and capped rule path depth in `server/authz`, rejected unconfigured empty-`Directory` `auth.DiskProvider` writes and bounded auth/config file reads to regular files (`<= 1 MiB` / `16 MiB`), enforced single-component `target` and path validation in `repos/reporter`, redacted URL credentials in `server` and `ra`, enforced proactive byte budgets in `svn/skel` and `svn/hashfile`, bounded `radav` `<S:txdelta>` spooling (`256 MiB`), `diff` buffering (`256 MiB`), `lz4.DecodeBlock` (`64 MiB`), and CLI `-F` reads (`64 MiB`), and added nil-receiver/typed-nil guards across `delta`, `wc`, `server/dav`, `svnsync`, `auth`, `config`, `props`, and `svn`.

## [0.2.3] - 2026-12-24

### Added
- Interactive line-oriented conflict resolver for `gosvn resolve` and multi-range `gosvn merge` (`p`, `df`, `e`, `m`, `r`, `mc`, `tc`, `mf`, `tf`, `base`, `s`, `q`, `?`), using stdlib `bufio` and existing `golang.org/x/term` with zero new dependencies.
- Multi-URL `gosvn checkout URL... [PATH]` support with percent-decoded default directory names and `E125002` validation (`#244`).
- Exported `client.ErrConflictsUnresolved` and optional `fs.DirEntry.ID` for zero-lookup unchanged-child skipping in `repos` directory diffs.
- Official Apache Subversion `1.15.0` conformance workflow (`.github/workflows/conformance.yml`, **50 / 50 packages passing**), CLI differential parity suite (`TestCLIParityWithSVN`), reproducible `scripts/bench-vs-svn.py` (`small`/`medium`/`large` profiles across `file://`, `svn://`, and `http://`), and documented conformance/benchmark baselines with per-case scaling charts in `docs/conformance.md` and `docs/conformance-results.md`.

### Changed
- **Major pure-Go (`CGO_ENABLED=0`) performance overhaul — 45 / 45 benchmark sweep vs. native C Apache `svn 1.15.0` across 500, 5,000, and 20,000 files (`file://`, `svn://`, `http://`):**
  - Fixed `O(N²)` recursive CTE join in `wc/update_editor.go` (`CROSS JOIN` + `t.kind='dir'`), added a flat full-WC `bumpRevisionsFullWC` fast path and `collectExternals` short-circuit, batched `RunWorkQueue`/`Revert`/legacy `entriesUpgrade`/`vacuumPristines` in SQLite `SAVEPOINT` transactions, cached checkout SQLite statements, and enabled `PRAGMA cache_size=-16384` + `PRAGMA mmap_size=67108864` on `wc.db` and `rep-cache.db` (`BenchmarkCheckout10kFiles`: `73.3 s` → **`1.90 s`**, **38.6× faster**).
  - Parallelized `file-install`, `file-commit`, `Status` `Lstat`/`ReadDir`, `update` missing-file crawl, and commit pristine writes via shared lock-free `wc/parallel.go` (`runParallel`), added copy-on-write working file clones (`clonefile(2)` on macOS APFS, `FICLONE` on Linux Btrfs/XFS), direct `O_CREATE|O_EXCL` + `Fstat` installs, inline `<= 64 KiB` delta/pristine staging, and lean 8-column pure-BASE `tryPureBaseStatus`.
  - Replaced sequential `GetDir`/`GetFile` walks in `client.Export` with a single `DoUpdate`-driven `exportEditor` + bounded async writer pool, consolidated `server/dav` `REPORT` FSFS lookups via `ralocal.UpdateMetaReader`, and streamed `<S:txdelta>` in `radav` (5k `http:// export`: `8,973 ms` → **`447 ms`**, **20× faster**).
  - Exposed FSFS `DirEntry.ID` so `repos` `deltaDirs` skips unchanged children in memory without opening both nodes (20k `update`: `668 ms` → **`352 ms`**), added refcounted POSIX `revFileCache` + cached `txn` index handles + prepared `rep-cache.db` lookups in `fs/fsfs`, buffered `gosvn` stdout (32 KiB), and switched `ra/ralocal` `GetFileRevs` staging from temp files to `spillbuf.Buffer`.
- Extracted `Cleanup` and `vacuumPristines` from `wc/workqueue.go` into `wc/cleanup.go`, streamed `O(1)`-memory SHA-1 in `verifyCommittedFile`, and removed struct-stored `ctx` from `svnsync.operation`.

### Fixed
- **Subversion 1.15.0 merge, conflict & CLI parity (`#236`–`#249`):** drove all subtree merge ranges in a single editor drive (`#241`), fixed binary/tree conflict data loss under `--accept=theirs-conflict`/`mine-conflict`/`theirs-full`/`mine-full` (`#240`, `#246`), aligned `--accept=working`, file text/EOL/property merging, executable-bit sync on merge-added files, automatic vs. reintegrate detection, `status` deleted-subtree collapsing (`#245`), CLI option/usage/error-message parity (`#242`, `#243`), HTTP `List` absolute paths/depths (`#247`), and eliminated false tree conflicts on unchanged locally deleted/obstructed directories (`#249`).
- **Empty property preservation repo-wide (`#248` + follow-up):** replaced `append([]byte(nil), value...)` with `bytes.Clone(value)` across `radav`, `rasvn`, `ra/ralocal`, `ra/inmem`, `client`, `repos`, `fs/fsfs`, `wc`, `delta`, and `svn/skel` (`ProplistToProps` / `propertyDiff`) so empty property values (`[]byte{}`) are never silently turned into `nil` deletions.
- **Security, panic safety & resource lifecycle:** hardened `wc/workqueue.go` skel validation (`len(arguments)`, `.IsAtom()`, `maxWorkItemDepth`), `workPath` error propagation, and `resolveWorkPath` containment (including `installPropertyReject`); bounded inline `<S:txdelta>` (256 MiB), legacy `.svn/entries` (64 MiB), `gosvn` `-F -` stdin (64 MiB), and `gosvn-httpd` config/password reads (16 MiB); guarded nil pointers/slices across `client/patch.go`, `client/merge_driver.go`, `wc/update_file.go`, `delta/svndiff_read.go`, `internal/flightlru`, `server/authz`, and `repos`; fixed `server/svnproto` repository close on disconnect (`TestSoak` FD leak), Windows `revFileCache` handle retention, format-32 optional pristine staging, and resolved CodeQL alert `#35` (**0 open alerts**).

## [0.2.2] - 2026-12-23

### Added
- Exported `props.Author` (`"svn:author"`) alongside `props.Date` and `props.Log`, standardizing `svn:*` property constant usage across the repository.
- Shared `internal/editcleanup` helpers (`Abort` and `AbortReport`) bounding editor and reporter teardown to a 5 s detached timeout.
- Streaming file-external installation (`InstallFileExternalReader` / `installPristineReader`) in `wc` so file externals stream through temporary files instead of buffering in RAM.
- Unified `svn 1.15.0`-compatible XML layout writer (`cmd/gosvn/xml.go`) for `--xml` and `--incremental` output across `status`, `log`, `info`, `list`, `proplist`, `propget`, and `diff --summarize`.
- Full-repo uncapped `golangci-lint` across Linux, macOS, and Windows in CI, with `modernize`, `fatcontext`, `bidichk`, and `mirror` enabled plus `js/wasm` (`-tags gosvn_no_modernc`) cross-compilation.

### Changed
- Eliminated N+1 SQLite queries in `wc.Database.Status` via per-walk caching of subtree `Info`, `WC_LOCK` rows, and parsed `svn:ignore`/`svn:global-ignores` patterns, and lazily parsed default `global-ignores` via `sync.OnceValue`.
- Coalesced `client.MergeinfoLogDepth` into a single descending `Log` range RPC instead of `O(R)` separate RA sessions, cached nested external `*wc.Database` handles in `client.Status`, replaced `addSubtreeMergeinfo`'s disk status walk with SQLite-only `WalkInfo`, and streamed/spilled `client.Cat` via `spillbuf.Buffer`.
- Streamed non-delta `repos.Dump` fulltexts directly from `fs.Root`, staged delta dumps via `spillbuf.Buffer`, streamed `repos.Load` checksum verification, and replaced upfront `Content-length` allocations in `readDumpRecord` with incremental growth above 64 KiB.
- Added positive-only bcrypt verification coalescing/LRU caching in `server/userdb.HTPasswdFile`, coalesced concurrent `server/dav` `activities.d` sweeps, preloaded disk `AuthzFile` in `parentIndex`, pooled/capped repository-backed `^/` config and authz reads at 16 MiB, and pooled 64 KiB FNV-1a-32x4 buffers in `fs/fsfs`.
- Streamed `radav` `GetMergeinfo` and `GetInheritedProps` reports, bounded `repos.Log` ascending traversal memory to `O(Limit)` via a ring buffer, and modernized Go 1.26 idioms across the codebase.

### Fixed
- **Subversion 1.15.0 CLI & client parity:** fixed swapped `%d`/`%D` keyword date formats and added `%H`/`%I`; expanded `^/` repository-relative targets across all CLI commands; defaulted `Client.Cat` operative revision to the peg revision; excluded branch-creation revisions from `mergeinfo --show-revs=eligible` and reported subtree mergeinfo with `-R`; refused `merge --reintegrate` when operative target revisions are missing and listed all missing ranges per subtree; compared local-copy replacements (files and directories) against `BASE` in `diff`; cleared `ACTUAL_NODE.properties` to `NULL` when `SetProperty` restores base properties; and wrote patch rejects for missing directories to the closest existing parent.
- **Security & bounds hardening:** bounded WebDAV control/REPORT XML decoding and propagated `413 MaxBytesError`, bounded `radav` `MERGE`/`LOCK` XML responses, validated DAV lock tokens and rejected query/fragment components in `radav.Session.Reparent`, bounded `rasvn` wire responses (128 MiB), `repos` report spill disk usage (256 MiB), `svn/skel` node count, `svn/hashfile` record/byte limits, `fs/fsfs` pack manifest/lock reads, and `client/patch` stream/compressed binary payloads.
- **Correctness & panic safety:** fixed `ra/inmem` `GetLocks` cross-directory prefix filtering and `Session.revision`/`Reparent` data races, fixed `mergeinfo.ToRevs` `math.MaxInt64` overflow, guarded `nil` callbacks/entries/documents across `client`, `wc`, `delta`, and `internal/svnutf`, propagated `WC_LOCK`/SQLite/vacuum errors, and expanded `ctx.Err()` cancellation checks across walks and protocol loops.

## [0.2.1] - 2026-12-22

### Added
- Listener-scoped `Server.BaseContext` hook on `server/svnproto.Server` for propagating parent contexts and cancellation into accepted `svn://` connections.
- Exported `svn.EntryUUID`, `svn.EntryCommittedRev`, `svn.EntryCommittedDate`, and `svn.EntryLastAuthor` property constants.
- Shared `internal/spillbuf` package staging payloads up to 256 KiB in pooled memory before spilling to temporary files with concurrent `io.NewSectionReader` readers.

### Changed
- Eliminated `4 × N` SQLite N+1 round-trips in `wc.Database.Status` and `WalkInfo` via a single `LEFT JOIN` subtree query across `NODES_CURRENT`, `NODES_BASE`, `ACTUAL_NODE`, and `LOCK`, backed by cached prepared statements and pre-parsed repository root URLs.
- Added an LRU delta-base link cache (`repBases`), `singleflight` coalescing on `cache.repos` and `filesystem.deltas`, and `io.NewSectionReader` (`pread`) + pooled 4 KiB `bufio.Reader`s for seek-free representation headers in `fs/fsfs`.
- Unified memory-first (`<= 256 KiB`) staging across `server/dav` (`PUT` payloads and `dav-source-*` base files), `radav` commit deltas and skelta prefetches, and `client.Export` (skipping redundant `Stat` round-trips when `svn:keywords` is unset or `svn:entry:*` properties are present).
- Added a direct `io.Copy` passthrough when EOL/keyword translation is inactive and pooled 32 KiB `bufio.Reader`/`bufio.Writer` instances in `props.Translate`.
- Streamed unified/git patch inputs in `client.Patch`, rotated 3 `bytes.Buffer`s without `mainText` aliasing in `client.Blame`, reused a single `[]snake` buffer across recursive Myers `midpoint` calls, switched `rasvn` wire encoding to `AvailableBuffer()` + `strconv.Append*`, coalesced `timedConn` read/write deadline updates in `server/svnproto`, and pooled config/group read buffers for zero-allocation SHA-256 cache hits.

### Fixed
- Enforced `os.Root` symlink containment during `client.Export` so symlinks in exported trees or externals cannot write outside the destination directory.
- Bounded `radav` per-origin authentication state (`maxAuthStates = 256`) with a fixed 64-stripe mutex array, added throttled 24h TTL sweeps of abandoned `dav/activities.d` files and orphaned FSFS transactions, and propagated `context.Context` cancellation into 3-way merges (`wc` updates and `client.Merge`).
- Resolved all GitHub CodeQL XSS, open-redirect, integer-bounds, and path-taint alerts across `server/dav`, `cmd/gosvn-httpd`, `fs/fsfs`, and `wc`, guarded `server/svnproto.Server.Shutdown` waiter goroutines with `recover()`, and refactored `gosvn-httpd` location loading to return structured errors instead of calling `log.Fatal`.

## [0.2.0] - 2026-12-22

### Added
- Built-in pure-Go `svn+ssh://` transport (`rasvn.NewSSHTunnel`, `rasvn.SSHTunnelOptions`, `-tags gosvn_no_ssh`) powered by `golang.org/x/crypto/ssh` by default when `$SVN_SSH` and `[tunnels] ssh` are unset, supporting `known_hosts` verification, `SSH_AUTH_SOCK` agents, `~/.ssh/id_*` private keys, password / `keyboard-interactive` authentication, and `[tunnels] ssh = builtin`.
- SSH host-key trust caching and interactive prompts via `auth.SSHServerTrust` (`svn.ssh.server`) and `auth.Prompt.SSHServerTrust` (failing closed on unknown keys when non-interactive and always failing closed on `known_hosts` key mismatches or revocations).
- Exported `auth.SSLTrust*` server certificate verification failure bitmasks.
- Optional in-process repository hook dispatch via `repos.Repository.WithHookRunner` (`repos.HookFunc`).
- Streaming `Action.OpenContent` reader callback for `client.Mucc` and streaming file imports in `client.Import`.
- Shared generic cost-bounded LRU + `singleflight` cache shard (`internal/flightlru`), quote-aware command tokenizer (`internal/cmdsplit`), and link-time version metadata (`internal/buildinfo`, `--version` across `gosvn`, `gosvnsync`, `gosvnserve`, and `gosvn-httpd`).
- Automated multi-platform GoReleaser release pipeline (`.goreleaser.yml` and `.github/workflows/release.yml`) publishing `CGO_ENABLED=0` archives and SHA-256 checksums for `linux`, `darwin`, and `windows` (`amd64` and `arm64`).

### Changed
- Working-copy commits (`wc.Commit` / `wc.CommitTargets`) now stream base checksums and stage detranslated working files to `.svn/tmp` instead of buffering all modified files in memory simultaneously.
- Pooled `zlib` readers, writers, and buffers across `delta` (`svndiff1`) and `fs/fsfs` packed revprops, with exact-size preallocated window buffers and stack-allocated window headers.
- Added `singleflight` cache-miss coalescing to `fs/fsfs` L2P index headers/pages, block reads, pack manifests, node properties, directories, and fulltexts, and cached parsed Apache group files in `gosvn-httpd`.
- Raised default `radav` HTTP `MaxIdleConnsPerHost` to match concurrent skelta prefetch workers and unlocked `wc.Database` statement-cache mutexes across `PrepareContext`.
- Detached post-commit, post-revprop-change, post-lock, and post-unlock hook execution from caller request cancellation via bounded `context.WithoutCancel` timeouts.
- Standardized repository-wide formatting with `gofumpt` and `gci` (`make format-check`).

### Fixed
- Added `recover()` containment and guaranteed pipe/channel completion across background streaming goroutines in `server/dav`, `radav`, `rasvn`, `fs/fsfs`, `wc`, `client`, and `cmd/gosvnserve`.
- Prevented caller slice mutation and length-mismatch panics in `wc` merge conflict marker recording, empty-name prefix bugs in `server/authz`, and untrusted wire error-code `int32` overflows in `rasvn` and `radav`.
- Replaced `config.New()` template parse panics with `sync.OnceValues` pre-parsed document cloning and hardened external tunnel process cleanup (`WaitDelay`, capped stderr).

## [0.1.0]

### Added
- Pure-Go Subversion client library (`client`), protocol-neutral repository access (`ra`), working-copy engine (`wc`), FSFS storage (`fs/fsfs`), repository coordination (`repos`), and mirroring (`svnsync`).
- Three repository-access backends: `ra/ralocal` (`file://`), `rasvn` (`svn://`, `svn+ssh://`), and `radav` (`http://`, `https://` WebDAV/DeltaV HTTPv2).
- Four CLI and server binaries: `cmd/gosvn`, `cmd/gosvnsync`, `cmd/gosvnserve`, and `cmd/gosvn-httpd`.
- WC-NG format 31 read/write support and format 32 read-only / upgrade support.
- Custom `database/sql` driver support for `rep-cache.db` and `gosvn_no_modernc` build tag.
- Shared intrusive LRU FSFS read caches and pooled DAV XML response buffers.
- Component architecture diagram (`docs/architecture.svg`).

### Changed
- **Breaking for library embedders**: `ra.Open` sessions no longer load user configuration or register a disk auth provider automatically. Call `cfg, err := config.Load("")` and pass `&ra.Callbacks{Config: cfg, Auth: auth.NewCommandLineBaton(cfg, false)}` to opt into CLI defaults. `DisableDiskCache` is deprecated and ignored.
- For `svn://`, auth providers now receive Apache's scoped `<svn://host:port> server realm` (including port 3690 when omitted).

[Unreleased]: https://github.com/otuschhoff/go-svn/compare/v0.2.4...HEAD
[0.2.4]: https://github.com/otuschhoff/go-svn/compare/v0.2.3...v0.2.4
[0.2.3]: https://github.com/otuschhoff/go-svn/compare/v0.2.2...v0.2.3
[0.2.2]: https://github.com/otuschhoff/go-svn/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/otuschhoff/go-svn/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/otuschhoff/go-svn/releases/tag/v0.2.0
