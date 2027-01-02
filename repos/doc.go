// Package repos implements the Apache Subversion repository coordination layer
// (ported from subversion/libsvn_repos 1.15.0), sitting between storage
// backends (fs / fsfs) and protocol or client layers (ra/ralocal, server/dav,
// server/svnproto, svnsync).
//
// # Repository Views and Concurrency
//
// [Open], [OpenWithCache], [OpenWithOptions], and [Create] open a [Repository]
// backed by an [fs.FS]. Derived configuration methods ([Repository.WithUser],
// [Repository.WithHookRunner], [Repository.WithHooksEnv],
// [Repository.WithClientCapabilities], [Repository.WithRevpropHooks], and
// [Repository.WithHistoryAuthz]) return lightweight value-copied views that
// share the underlying filesystem handle without mutating existing views, so
// concurrent requests can safely attach per-request identities and authz
// callbacks.
//
// # Subsystems and Invariants
//
//   - Commits and properties: [Repository.BeginTxnForCommit],
//     [Repository.OpenTxn], [Repository.GetCommitEditor], [Repository.CommitTxn],
//     [ValidateWriteProp], and [ValidateNodeWriteProp] enforce Subversion
//     property syntax/UTF-8/LF rules, reject non-regular `svn:wc:*`/`svn:entry:*`
//     properties and malformed or NUL-containing `svn:mergeinfo` (`E200020`
//     evaluated ahead of generic `E125005`/`E125017` checks per
//     `svn_repos_fs_change_node_prop`), perform out-of-date and copy-source
//     authorization checks (including root "/" child traversal), strip ephemeral
//     `svn:txn-*` flags, and run start/pre/post-commit hooks.
//   - Locks: [Repository.Lock], [Repository.Unlock], [Repository.LockMany], and
//     [Repository.UnlockMany] run per-path pre-lock/pre-unlock hooks (honoring
//     hook-supplied lock tokens) and coalesce post-lock/post-unlock invocations.
//   - History, replay, and update reporter: [Repository.Log],
//     [Repository.GetLocations], [Repository.GetLocationSegments],
//     [Repository.GetDeletedRev], [Repository.GetInheritedProps],
//     [Repository.GetMergeinfo], [Repository.Replay], and
//     [Repository.BeginReport] implement authz-filtered history walks,
//     inherited-property ancestor traversal (verifying target existence,
//     skipping unreadable ancestors, and filtering to regular properties),
//     mergeinfo queries (omitting unreadable requested targets and descendants
//     while inheriting ancestor svn:mergeinfo under the requested inheritance
//     mode without filtering intermediate ancestors), and spill-backed
//     working-copy state reconciliation.
//   - Dump and load streams: [Dump] and [Load] serialize and apply Subversion
//     dumpstream versions 1, 2, and 3 (fulltext and svndiff deltas) with MD5
//     and SHA-1 verification, revision-range filtering, optional commit hook
//     dispatch, and per-revision progress notifications.
//   - Repository administration: [Repository.Pack], [Repository.Verify],
//     [Repository.ListTransactions], [Repository.PurgeTransactions],
//     [Repository.ChangeTxnProp], [Repository.RemoveLocks],
//     [Repository.SetUUID], [Repository.Info], and [Repository.Hotcopy] /
//     [Hotcopy] expose `svnadmin`-class maintenance and live backup primitives.
package repos
