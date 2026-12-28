// Package svnproto implements the Subversion ra_svn (svn:// and svn+<tunnel>://)
// server protocol compatible with Apache Subversion 1.15.0's svnserve.
//
// # Server Lifecycle, Deadlines, and Concurrency
//
// [Server.Serve] accepts TCP/Unix listener connections with optional concurrency
// bounding (MaxConnections via a zero-byte-element semaphore channel), exponential
// accept backoff under descriptor exhaustion, and coordinated [Server.Shutdown]
// cancellation. [Server.ServeConn] serves an arbitrary [io.ReadWriter] stream
// (including inetd and SSH tunnel modes). When the supplied stream implements
// [net.Conn], [Server.ServeConn] enforces optional HandshakeTimeout,
// IdleTimeout, and WriteTimeout deadlines with coalesced SetReadDeadline /
// SetWriteDeadline refreshes; non-[net.Conn] streams (such as stdin/stdout
// pipes in inetd or SSH tunnel mode) receive no deadline wrapper and rely on
// caller-driven context cancellation or closing the stream to unblock I/O.
//
// # Framing Budgets, Error Chains, and Log Safety
//
//   - Control frames are capped at 4,096 items / 64 KiB, and command headers are
//     capped at 262,144 items / 64 MiB by default (scaling proportionally when a
//     larger MaxRequestSize is configured).
//   - Error serialization walks up to 64 unwrap hops iteratively via
//     boundedSVNError (safe against cyclic wrappers, wide multi-errors, and
//     typed-nil *svn.Error values) and emits only public SVN error
//     codes/messages without leaking local paths or credentials.
//   - Commit property validation follows Apache svnserve /
//     libsvn_repos/fs-wrap.c:svn_repos_fs_change_node_prop precedence:
//     non-nil svn:mergeinfo values are checked for NUL terminators and bounded
//     O(N log M) syntax/inheritance validity (E200020) before generic
//     repos.ValidateWriteProp UTF-8/LF/date validation (E125005/E125017), and
//     get-file-revs closes delta streams deterministically on mid-stream errors
//     or context cancellation.
//   - Structured slog diagnostics check Logger.Enabled upfront, emit typed
//     LogAttrs without interface boxing, and strip control characters from
//     remote host, username, and repository attributes to prevent log injection.
package svnproto
