# Changelog

All notable changes to `go-svn` will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
(currently pre-1.0).

## [Unreleased]

### Added
- Standalone `gosvnadmin` CLI (`cmd/gosvnadmin`, packaged in GoReleaser) and `repos` administration APIs (`Pack`, `Verify`, `ListTransactions`, `PurgeTransactions`, `ChangeTxnProp`, `RemoveLocks`, `SetUUID`, `Info`, and `Hotcopy`), plus `fs` packing/verification/hotcopy/transaction capabilities (`fs.Packer`, `fs.FullVerifier`, `fs.TxnAdmin`, `fs.Hotcopier`) and `repos.Dump`/`Load` revision-range, hook, and progress options.

### Fixed
- `gosvn patch` reads `--strip` in decimal even with leading zeroes and reports invalid counts before inspecting patch targets.
- `gosvn lock` and `unlock` now process repeated targets once, report mixed paths and URLs like Apache SVN, and check working copy nodes and required unlock tokens before changing any locks. Embedders can use `client.Client.PrepareLockTargets` for the same checks.
- `gosvn propget` accepts `--no-newline` on a single revision property even with depth options. Property reads now report incompatible options in Subversion order.

## [0.3.0] - 2026-12-31

### Added
- **Backend-neutral `fs` capability interfaces & FSFS APIs:**
  - `fs.BatchLocker` (`fs.BatchLockTarget`, `fs.BatchLockResult`, `fs.BatchUnlockTarget`) implemented by `(*fsfs.FS).LockBatch` / `UnlockBatch` for single-lock coalesced multi-path lock batches (`#427`).
  - `fs.UUIDSetter`, `fs.InstanceIdentifier`, `fs.Verifier`, `fs.FilteredMergeinfoRoot`, `fs.InheritedMergeinfoRoot`, `fs.OptimalDirOrderRoot`, and `fs.TxnRootInspector`, plus `fs.ChangeKind.Valid` / `String` (`#461`, `#465`, `#469`, `#474`).
  - `(*fsfs.Root).MergeinfoForPaths` (`svn_fs_get_mergeinfo2`), `(*fsfs.Root).OptimalDirOrder` (`svn_fs_dir_optimal_order`), `(*fsfs.TxnRoot).FileLength`, `fsfs.CacheConfig` / `fsfs.DefaultCacheConfig`, and enum validators `fsfs.Layout.Valid`, `fsfs.Addressing.Valid`, and `fsfs.Compression.Valid` (`#431`, `#458`, `#465`, `#470`, `#474`).
- **Server, repository, delta & client APIs:**
  - `server.DefaultCache`, `server.OpenPooledRepository`, and `server.CloseIdleRepositories` for pooled repository handles and shared default FSFS read caches across `gosvn-httpd` and `gosvnserve` (`#431`).
  - `repos.ValidateNodeWriteProp` and `(*repos.Repository).InstanceID` (`#401`, `#444`).
  - `(*delta.TreeNode).Clone` (`#443`), `client.DiffOptions.RequireSameRepository` (`#438`), and `svn/path.DirentIsCanonical` (`#395`).
- **Networking & diagnostic URL helpers:**
  - `ra.Callbacks.DialContext` for caller-supplied TCP dialers on `svn://` sessions (`#331`).
  - `ra.RedactURL`, `ra.SanitizeURL`, and `server.HasAmbiguousUserinfo` for stripping credentials, queries, and fragments from URL diagnostics (`#333`, `#334`, `#340`).
- **Working-copy & externals APIs:**
  - `wc.PrepareCheckout` for resumable checkout setup and `wc.Database.LockCommitTargets` / `wc.CommitTargetLocks` for pre-locking multi-WC commits (`#300`, `#339`).
  - `wc.RemoveDirectoryExternal` and sentinel errors `wc.ErrExternalDetached`, `wc.ErrExternalRestore`, and `wc.ErrExternalParentCleanup` (`#336`, `#339`).
  - `wc.CleanupOptions.KeepLocks` to preserve other clients' locks during cleanup (`#292`).
  - `svn/path.CanonicalizePegTarget` and `svn.ErrExternalsProcessingMessage` (`#339`).
- **Bounded DAV XML property helpers (`radav/davxml`):**
  - `UnescapeLocal`, `ValidPropertyTag`, and `ValidPropertyTagSyntax` for reversible escaping and validation of multi-colon and Unicode DAV property names (`#340`).
  - Stream/tag limits `MaxPropertyDecoderOutputBytes` (`64 MiB`), `MaxPropertyTagRawBytes` (`256 KiB`), `MaxPropertyDecoderTagBytes` (`2 MiB`), `ErrPropertyXMLTooLarge`, and `ErrPropertyTagTooLarge` (`#340`).
- **Apache 1.15.0 daemon conformance, fuzz & release-assurance tooling:**
  - Full Layers A–C Apache Subversion `1.15.0` dual-daemon E2E harnesses, differential daemon fuzzers, and **100% official Apache `1.15.0` cmdline suite coverage** across all **62 HTTP (`gosvn-httpd`)** and **58 `svnserve` (`gosvnserve`)** test suites with per-category timing telemetry (`#406`–`#408`, `#412`–`#418`, `#421`, `#433`).
  - Differential Apache Subversion oracles (`mod_dav_svn`, `svnserve` authz/locks, TLS, `svnsync`, FSFS format/pack/verify, WC-NG hand-off) and multi-WC / DAV wire fuzzers (`#297`, `#298`).
  - CI quality gates: full-tree integration lint, `deadcode`, `benchstat`, diff coverage, SBOM attestation, Cosign release signing, PR release dry-runs, and weekly NilAway audits (`#309`, `#312`, `#317`–`#319`).

### Changed
- **Storage & FSFS performance (`fs/fsfs`):**
  - Implemented single-pass `O(depth)` `MergeinfoForPaths` (`-89.31%` time/op, `-88.95%` B/op, `-88.98%` allocs/op at depth 16), pruned `Mergeinfo` DAG crawls via `minfo-cnt` / `minfo-here`, and added sharded `Cache.changes` (`PathsChanged`) with singleflight coalescing (`-90.14%` time/op, `48` → `4` allocs/op) and zero-`cloneNode` internal `readNode` / `readRootNodeAt` cache hits (`#463`, `#470`, `#474`, `#475`).
  - Streamed `(*FS).Verify` `P2L-INDEX` verification through pooled 64 KiB `checkMD5` and 4 KiB `bufio.Reader` (`4 allocs/op`, eliminating up to `256 MiB` heap buffers), slab-encoded directory entries, replaced `O(depth²)` auto-merge `nodeAt` re-walks, and eliminated duplicate packed-revprop reads in `ChangeRevisionProp` (`-28.57%` allocs/op) (`#464`, `#466`, `#472`, `#477`).
  - Cached directories exceeding a single cache shard (`#303`), coalesced `readNode` and canceled-leader cache retries (`#376`, `#377`), added `O(depth)` `ClosestCopy`, stamp-validated revprop manifest caching, zero-copy `noderev` / `changes` parsing, pooled txn/commit/revprop/lock/tree scratch buffers, retained `rep-cache.db` SQLite handles, and non-fsync lock digest writes with coalesced ancestor-index updates (`#378`, `#427`, `#430`, `#445`, `#446`, `#450`, `#451`, `#454`, `#457`, `#459`).
- **Repository & server performance (`repos`, `server`, `server/dav`, `server/authz`, `server/svnproto`, `cmd/gosvn-httpd`):**
  - Pooled open repositories across `gosvn-httpd` and `gosvnserve` with a shared default FSFS cache (`#431`, `#434`), added 2-level `(path, UUID, rev)` caching for in-repository `^/authz` rules with 0 allocs on hits (`#432`), and decoupled `repos` from concrete `*fsfs.FS` / `*fsfs.Root` types via `fs` capability interfaces (`#473`, `#474`).
  - Cut allocations across `repos` Dump/Load codecs, `hooks-env`, `Log` target scratch, canonical ancestor walks, `reportStream` / `reportKeys`, and `Replay`/`Report` maps (`#366`–`#368`, `#375`, `#402`–`#405`).
  - Streamed `PROPFIND Depth:1` and directory `GET` responses in `O(1)` buffer memory (`#352`), pooled `PROPFIND`/`PUT`, `authz`, and `svnproto` `get-file` buffers, eliminated suffix-glob allocations in `server/authz.Authz.Check`, deduplicated `gosvn-httpd` hot-reloaders, and trimmed DAV / `svnproto` wire allocations (`#323`, `#347`, `#348`, `#360`–`#362`, `#387`, `#388`, `#390`, `#396`, `#397`, `#399`).
- **Core hot paths & internal cleanup:**
  - Added rolling `xdelta` hashing, double-copy RLE, and reused decode scratch in `delta`, zero-alloc hot paths in `wc`, `svnsync`, `props`, `mergeinfo`, `svn` (`ParseDate`, `hashfile`, `skel`), and `ra.RedactURL`, bounded `ralocal` `entryRevProps` caching, and cached OS user / lock hostnames (`#328`, `#329`, `#332`, `#334`, `#393`, `#394`, `#420`, `#435`, `#440`).
  - Isolated legacy Apache `{SHA}` htpasswd verification in `server/userdb/htpasswd_legacy_sha.go` (`#341`) and consolidated typed-nil, context, hex-digest, and mode helpers across `fs/fsfs`, `repos`, `server`, and `cmd/gosvn-httpd` (`#350`, `#357`, `#372`, `#380`, `#467`, `#473`, `#477`).

### Fixed
- **Working copy & externals parity (`#273`–`#371`):**
  - Hardened externals across `checkout`, `update`, `switch`, `export`, `status`, and `mv`: dropped/locked/moved/edited external recovery, atomic unregistration, `txGate` serialization, and scoped workqueue replay (`#276`, `#286`, `#290`, `#316`, `#335`, `#336`, `#339`, `#363`).
  - Fixed BASE-node locking (`#275`, `#278`), `--set-depth` local cropping (`#274`), non-merging `import` (`#273`), directory-before-child `update` and edit-order `export` (`#279`, `#280`), cross-client WC lock respect (`#292`, `#300`), and `-r HEAD` moves (`#338`).
  - Aligned status, diff, copy, move & revert edge cases: unversioned/case-folded/below-file status (`#307`, `#349`), changelist-filtered revert and copied/moved child changelists (`#325`, `#337`), move-deleted listing & copied-delete diffing (`#326`, `#327`), kind obstructions, missing-disk copies, missing-parent update restoration, symlink-parent guards, and `svn`-compatible diagnostics (`#281`–`#284`, `#287`, `#291`, `#293`, `#313`, `#342`, `#344`, `#353`, `#358`, `#371`).
- **Client CLI, URLs & dates (`#289`, `#343`, `#364`, `#369`, `#370`, `#393`, `#420`, `#422`, `#424`–`#426`, `#428`, `#429`, `#436`–`#439`):**
  - Aligned `gosvn` CLI parity with Apache `1.15.0` across `diff --summarize` (text & incremental XML, cross-repo UUID/root checks, credential masking, literal `@`, and `{DATE}` revisions), `status` XML/warnings/ignores, `diff -x` grouped switches, `blame` ranges, `log` revision/option validation, `cat`/`list` error continuation, `info` items, property XML encoding, and node/revprop peg handling (`#422`, `#424`–`#426`, `#428`, `#429`, `#436`–`#439`).
  - Aligned `svn.ParseDate` Apache `{DATE}` formats, integer-microsecond arithmetic, `Z`-stop handling, `dated-rev-report`, and RA wire timestamps (`#393`, `#409`, `#420`), plus repository-path URL quoting (`#289`), percent-encoded peg separators (`#364`), target-before-source mergeinfo in `ResolveRevision` (`#343`), literal revprop read targets (`#369`), and `blame` on missing unmodified working files (`#370`).
- **FSFS, `fs`, `delta`, `repos` & `svnsync` (`#285`–`#379`, `#382`–`#385`, `#391`, `#395`, `#401`, `#435`, `#440`, `#442`–`#444`, `#447`–`#449`, `#452`, `#453`, `#455`, `#456`, `#458`, `#460`–`#462`, `#468`, `#471`, `#476`, `#478`):**
  - Aligned FSFS concurrent transaction auto-merge (`dirStructureChanged`, atomic staged rollback), `fold_change` / `process_changes` ordering and descendant pruning, `fsfs.conf` / `db/format` / `db/uuid` parsing (`instanceID` gated to format >= 7), `OpenTxn` teardown & legacy dir-delete locks, crash-safe `LockBatch` index ordering, `rep-cache` fail-stop, and `fs.Open` 3-tier error ranking (`#444`, `#447`–`#449`, `#452`, `#453`, `#458`, `#461`, `#462`, `#468`, `#476`).
  - Honored `zlib` compression levels on create (`#285`), `CompressPackedRevProps` (`#378`), `VerifyBeforeCommit`, and linear delta-chain shards (`#379`); allowed literal backslashes in FSFS/report paths (`#294`); hardened `delta` `svndiff`, `Apply`, `WindowHandlerFunc`, `DepthFilter`/`PathDriver`/`Trace`/`Compose`/`Cancel`, and `TreeBuilder` conformance (`#435`, `#440`, `#442`, `#443`).
  - Consolidated commit `svn:mergeinfo` validation across `repos`, `server/dav`, and `server/svnproto`, preserved `r0` revprops on non-empty `Load`, enforced Apache `hooks-env` syntax/continuations, fixed `DatedRevision`/`MergeinfoChanges`/`Log` authz & `HEAD` handling, aligned `GetInheritedProps`/`GetMergeinfo`, `Text-copy-source-md5`, wildcard all-zero checksums, Windows drive-relative paths in `svn/path`, `svnsync` `r0` mergeinfo stripping, `zlibcompat` `maxDist`, and `diff`/`diff3` conflict-marker newlines (`#322`, `#329`, `#368`, `#372`–`#374`, `#382`–`#385`, `#391`, `#395`, `#401`).
- **Server & daemon conformity (`#294`–`#361`, `#388`–`#390`, `#397`, `#398`, `#410`, `#411`, `#416`, `#419`):**
  - Aligned `server/dav` multi-header `X-SVN-Options` / `Accept-Encoding` qvalues, wildcard & fulltext `PUT` base MD5 checks without `spillbuf`, HTTPv1 VCC `CHECKOUT` and skelta switched-target `linkpath` mapping, RFC 9110 `HEAD` `Vary` / `If-None-Match` / `Host` validation, and closing `file-revs` deltas (`#294`, `#361`, `#388`, `#389`, `#397`, `#398`, `#410`, `#411`).
  - Aligned `server/svnproto` `get-dir` / `stat` / `list` dirent date semantics, `E160037` diagnostics, commit `svn:mergeinfo` validation, `file-rev` delta closing, and `gosvnserve` connection limits (`#304`, `#356`, `#390`, `#416`, `#419`).
  - Aligned `gosvn-httpd` with Apache `httpd`: Basic auth `<LimitExcept>`, 401 HTML challenges, `Authorization` cardinality, `ServeMux` mount prefixes, `307`/`308` redirects, TLS 1.2+, graceful shutdown, and SHA-256 htpasswd reloads (`#305`, `#333`, `#345`, `#346`, `#348`, `#359`).

### Security
- **Path & URL confinement (`ra`, `radav`, `ra/ralocal`, `server/dav`, `fs/fsfs`):**
  - Confined `radav` and `ralocal` relative paths and untrusted server update/replay/PROPFIND child entries against cross-origin hrefs, `..`, `.`, `//`, `%2f`, and NUL traversal (`#334`, `#340`).
  - Validated advertised `SVN-Repository-Root` and HTTPv2 DAV stubs anchored to the immutable `OPTIONS` discovery URL, rejected bare `?` / `#` on `file://`/`http://`/`https://` URLs, and redacted credentials across malformed URLs, error chains, CLI summaries, and HTTP `Location` redirects (`#333`, `#334`, `#340`, `#438`).
  - Enforced Apache `path_valid` UTF-8/control-byte checks on FSFS writes and locks, canonicalized physical lock-gate keys, and rejected `OpenTxn` copyfrom nodes missing predecessors (`#449`, `#456`, `#476`).
- **Bounded parsing, cycle/overflow hardening & auth safety:**
  - Added stack-first `repChainTracker` immediate delta-chain cycle/forward-base rejection, predecessor monotonicity checks, `SVN_MAX_OBJECT_SIZE` L2P/P2L index bounds, 32-bit/`js/wasm` revprop pack/manifest offset guards, `int64` overflow checks across mergeinfo counts, txn/copy/protorev sequences, and commit L2P/P2L tables, and bounded `OpenTxn` / `recordData` / `rep-cache` / `svndiff` section reads (`#435`, `#454`–`#456`, `#460`, `#471`, `#472`, `#476`–`#478`).
  - Replaced `davxml.PropertyDecoder`'s 16-pass regex loop with a 64 MiB-bounded `O(N)` streaming reader, guarded `(nil, nil)` skelta delta handlers, and capped `GetDir` preallocation (`#340`).
  - Enforced fail-closed zero-value `server/authz.Authz` (`#324`), validated htpasswd APR1 digests (`#396`), added INI injection guards and context-aware Windows `svnio.RenameContext` (`#332`), UTF-8/NUL/external validation and 1024 B MIME sniff cap (`#328`), `rasvn` credential-buffer zeroing and SSH/SASL bounds (`#330`), and bounded `svnproto`/`dav`/`authz`/`userdb` streams (`#323`, `#324`, `#355`, `#360`).
  - Recovered `fs.Opener` panics and closed leaked error handles (`#465`, `#469`), eliminated 12 NilAway nil-dereference findings (`#320`), sanitized structured `slog` attributes against log injection (`#321`, `#362`), and added typed-nil `context.Context` / error / interface guards across core packages (`#351`, `#359`, `#365`, `#376`–`#380`, `#387`, `#392`, `#394`, `#397`, `#399`, `#461`).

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

[Unreleased]: https://github.com/otuschhoff/go-svn/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/otuschhoff/go-svn/compare/v0.2.4...v0.3.0
[0.2.4]: https://github.com/otuschhoff/go-svn/compare/v0.2.3...v0.2.4
[0.2.3]: https://github.com/otuschhoff/go-svn/compare/v0.2.2...v0.2.3
[0.2.2]: https://github.com/otuschhoff/go-svn/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/otuschhoff/go-svn/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/otuschhoff/go-svn/releases/tag/v0.2.0
