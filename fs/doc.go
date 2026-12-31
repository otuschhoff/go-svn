// Package fs defines the backend-neutral Apache Subversion repository
// filesystem contract ([FS], [Root], [Txn], [TxnRoot]) alongside optional
// capability interfaces ([TxnOpener], [BatchLocker], [UUIDSetter],
// [InstanceIdentifier], [Verifier], [FilteredMergeinfoRoot],
// [InheritedMergeinfoRoot], [OptimalDirOrderRoot], [CopiedFromRoot],
// [NodeComparatorRoot], [StoredFileInfoRoot], and [TxnRootInspector]) and the
// backend opener registry ([RegisterOpener], [Open]).
//
// Backends such as [github.com/otuschhoff/go-svn/fs/fsfs] register an [Opener]
// during package initialization. Callers that want backend auto-detection
// import the desired backend package (for side effects or directly) and call
// [Open]. When multiple backends are registered, [Open] probes them in order,
// aborts immediately on context cancellation/timeout, and ranks failures by
// specificity: concrete backend errors (such as [svn.ErrFSCorrupt] or OS
// permission errors) take precedence over unsupported-format errors
// ([svn.ErrFSUnsupportedFormat], [svn.ErrFSUnknownFSType]), which in turn take
// precedence over generic missing-backend errors ([svn.ErrFSNotFound]).
//
// # Snapshots, Transactions, and Concurrency
//
//   - [Root] represents an immutable committed revision tree and is safe for
//     concurrent reads across goroutines.
//   - [Txn] and [TxnRoot] represent a mutable uncommitted transaction rooted at
//     a base revision; implementations serialize concurrent mutations on the
//     same transaction handle and persist state so [TxnOpener.OpenTxn] can
//     resume multi-request edits (such as HTTPv2 WebDAV commits).
//   - Repository paths passed to [Root], [TxnRoot], and lock methods are
//     POSIX-style '/'-separated UTF-8 paths; NUL bytes are rejected with
//     [svn.ErrFSPathSyntax].
//
// # Lifecycle, Optional Capabilities, and Errors
//
//   - Backends that cache open revision or representation-cache descriptors
//     implement [io.Closer]; callers should close opened [FS] handles when
//     finished to release file descriptors deterministically.
//   - Callers can type-assert optional backend capabilities without importing
//     a concrete storage package: [BatchLocker] for coalesced lock/unlock
//     batches, [TxnOpener] for multi-request transaction resumption,
//     [UUIDSetter] and [InstanceIdentifier] for repository/instance identity,
//     [Verifier] for index verification, [FilteredMergeinfoRoot] and
//     [InheritedMergeinfoRoot] for authz-filtered and inherited mergeinfo
//     queries, [OptimalDirOrderRoot] for sequential directory entry ordering,
//     [CopiedFromRoot], [NodeComparatorRoot], and [StoredFileInfoRoot] for
//     single-lookup copy origins, representation-key comparisons, and stored
//     file digests, and [TxnRootInspector] for transaction file lengths,
//     checksums, and base-node comparisons.
//   - Domain failures carry [svn.Code] sentinels inspectable via [errors.Is],
//     including [svn.ErrFSNotFound], [svn.ErrFSAlreadyExists],
//     [svn.ErrFSConflict], [svn.ErrFSPathAlreadyLocked], [svn.ErrFSNoSuchLock],
//     [svn.ErrFSBadLockToken], and [svn.ErrFSCorrupt].
package fs
