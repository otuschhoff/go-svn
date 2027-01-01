// Package fsfs implements Apache Subversion's filesystem-backed repository
// storage engine (`libsvn_fs_fs` 1.15.0) in pure Go (`CGO_ENABLED=0`).
//
// # Supported Formats and Addressing
//
// [Open], [OpenWithCache], [OpenWithOptions], and [Create] support FSFS formats
// 1, 2, 3, 4, 6, 7, and 8 (format 5 was never released by Subversion):
//
//   - Formats 1–2 use [LayoutLinear] and [AddressingPhysical] with global
//     base-36 node/copy counters in `db/current`.
//   - Formats 3–6 add [LayoutSharded], prototype revision files under
//     `db/txn-protorevs`, packed revision shards (`*.pack`), `db/fsfs.conf`,
//     representation sharing (`db/rep-cache.db`), and packed revision
//     properties (`db/revprops/*.pack`, defaulting `revprop-pack-size` to
//     16 KiB uncompressed or 64 KiB when `compress-packed-revprops = true`).
//   - Formats 7–8 default to [AddressingLogical] (`L2P-INDEX` and `P2L-INDEX`
//     varint tables verified by [FS.Verify] and configured via `[io]` in
//     `db/fsfs.conf`), instance IDs in `db/uuid`, and (in format 8) LZ4 delta
//     compression ([CompressionLZ4]) and `WITHOUT ROWID` `rep-cache.db` schemas.
//
// # Caching, Coalescing, and Concurrency
//
//   - [Cache] partitions memory across independent, 16-way sharded
//     cost-bounded LRUs (headers, L2P pages, directories, node revisions,
//     changed-path lists, legacy node origins, txdeltas, fulltexts, node
//     properties, content-hashed revprop packs, and read blocks) with
//     singleflight miss coalescing. Multiple [FS] handles may share one [Cache]
//     via [OpenWithCache].
//   - On POSIX platforms, each [FS] caches open immutable revision/pack file
//     descriptors with reference-counted eviction; [FS.Close] releases idle
//     descriptors and `rep-cache.db` immediately. Setting
//     [OpenOptions.KeepRepCacheOpen] retains the `rep-cache.db` SQLite
//     connection and its prepared `SELECT`/`INSERT` statements across commits
//     and resumed `OpenTxn` steps until [FS.Close].
//   - Uncommitted transaction scratch files (`db/transactions/<id>.txn/*`) use
//     atomic temp-file replacement without `fsync` (preserving existing target
//     permissions and retrying past stale `.t<seq>` staging files), whereas
//     `db/txn-current` and commit publication (`db/revs/<rev>`,
//     `db/revprops/<rev>`, and `db/current`) strictly `fsync` both file data
//     and parent directories (with `allocateSequencedTxn` also self-healing
//     past any orphaned `<base>-<seq>.txn` directories).
//   - Writes serialize across goroutines and native Subversion processes using
//     both in-process keyed gates and OS advisory locks (`db/write-lock`,
//     `db/txn-current-lock`, and per-transaction `protorev-lock`), confining
//     transaction, `protorev`, `rep-cache.db`, revision-property, `node-origins`,
//     and advisory-lock operations under `os.OpenRoot(<repo>/db)` while keeping
//     `<repo>` and `<repo>/db` symlink-addressable.
//
// # Pure-Go SQLite Build Tag
//
// Representation sharing (`db/rep-cache.db`) uses `modernc.org/sqlite` over a
// per-repository `os.OpenRoot`-confined `sqlite/vfs.VFS` by default; build with
// `-tags gosvn_no_modernc` and set [OpenOptions.RepCacheDriver] to supply an
// alternative `database/sql` driver or operate read-only without bundling SQLite.
package fsfs
