// Package fs defines the backend-neutral Apache Subversion repository
// filesystem contract ([FS], [Root], [Txn], [TxnRoot], [TxnOpener], and
// [BatchLocker]) and backend opener registry ([RegisterOpener], [Open]).
//
// Backends such as [github.com/otuschhoff/go-svn/fs/fsfs] register an [Opener]
// during package initialization. Callers that want backend auto-detection
// import the desired backend package (for side effects or directly) and call
// [Open].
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
package fs
