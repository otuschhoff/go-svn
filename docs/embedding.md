# Embedding go-svn

Use `client.New` for user-facing operations and `ra.Open` when an application
needs protocol-level control. Both APIs take contexts and return errors wrapping
sentinels from the `svn` package, so callers can use `errors.Is`.

## High-level client

```go
callbacks := &ra.Callbacks{
    Notify: func(event notify.Notify) {
        // Translate semantic events into logs or UI updates.
    },
}
svnClient := client.New(callbacks)
revision, err := svnClient.Checkout(ctx, repositoryURL, destination, svn.InvalidRevnum,
    wc.UpdateOptions{Depth: svn.DepthInfinity})
```

The high-level client registers local, svnserve, and DAV backends. Working-copy
methods open and close WC-NG databases internally. If an application opens a
`wc.Database` or `ra.Session` itself, it must close it.

## Credentials

Library sessions do **not** load user configuration or register a disk auth
provider automatically. To opt into the same defaults as `gosvn` and
`gosvnsync`, load configuration explicitly and pass a command-line baton:

```go
cfg, err := config.Load("") // or pass a custom config directory
if err != nil {
    return err
}
callbacks := &ra.Callbacks{
    Config: cfg,
    Auth:   auth.NewCommandLineBaton(cfg, false), // true for --no-auth-cache (read, do not save)
}
```

The baton is non-interactive unless you set its `Prompt` callbacks. Supplying
only `Config` does not enable the disk cache, and `DisableDiskCache` is
deprecated and ignored. You can also construct an `auth.Baton` from custom
providers appropriate to your application. Avoid embedding passwords in
repository URLs; services should use bounded, non-interactive providers and
fail when credentials are unavailable. Callers driving authentication
themselves should call `Baton.Accepted` only after a credential succeeds.

For local replay, `ra.Open` with a `file:` URL and nil callbacks preserves the
caller's revision author.

For `svn://`, providers now receive Apache's `<svn://host:port> server realm`
(including port 3690 when omitted) instead of the bare server realm. Use
`auth.NewDiskProvider(filepath.Join(configDir, "auth"))` for Apache's plaintext
`svn.simple` cache. There is no fallback to unscoped entries. The realm on
returned credentials is also set to the scoped value before saving.
For compatibility, `Prompt.Simple` and `Prompt.AllowPlaintext` still receive
the **bare** server realm, unlike Apache's scoped prompts. Do not use that
argument alone as a cache key. DAV and tunnel authentication are unchanged. For `svn+ssh://`, `rasvn` uses a
built-in pure-Go SSHv2 transport (`!gosvn_no_ssh`) by default—verifying host
keys against `known_hosts` and `auth.SSHServerTrust` (failing closed on unknown
keys unless `Prompt.SSHServerTrust` accepts, and always failing closed on key
mismatches)—unless `$SVN_SSH`, `[tunnels] ssh` (other than `builtin`), or
`Callbacks.Tunnel` (such as `rasvn.NewSSHTunnel(...)`) overrides it.

## Network policy for svn://

`Callbacks.DialContext` opens every TCP connection of `svn://` sessions,
including those that the high-level client opens later. To check the address
that is really used, after the name lookup, set `Control` of a `net.Dialer`:

```go
dialer := &net.Dialer{
    Timeout: 10 * time.Second,
    Control: func(network, address string, _ syscall.RawConn) error {
        target, err := netip.ParseAddrPort(address) // an IP address, never a name
        if err != nil {
            return err
        }
        if !allowed(target.Addr().Unmap()) {
            return errBlocked
        }
        return nil
    },
}
svnClient := client.New(&ra.Callbacks{DialContext: dialer.DialContext})
```

`Control` runs for each address that the dialer tries. If all are refused, the
operation fails and `errors.Is(err, errBlocked)` is true. There is no second
attempt without the policy.

`DialContext` covers `svn://` only. A service that accepts untrusted URLs or
repositories must control every other scheme as well:

- `http://` and `https://`: set `Callbacks.HTTP` to a client whose transport
  uses the same dialer.
- `svn+ssh://` and other tunnels: set `Callbacks.Tunnel`, for example to
  `rasvn.NewSSHTunnel` with `SSHTunnelOptions.DialContext`, or to a function
  that returns an error. If it is nil, the built-in SSH client dials on its own,
  and a configured tunnel starts a program.
- `file://` opens local repositories without a callback. Reject it before the
  call.

Checking the scheme of the first URL is not enough. Externals can name any
scheme; `IgnoreExternals` turns off externals only. The repository root comes
from the server, and `^/` targets and later requests use it.

## Concurrency and cancellation

Treat a repository session and writable working-copy database as operation
scoped unless a backend documents stronger concurrency guarantees. Pass one
context through the complete operation. Cancellation interrupts protocol I/O
and causes an in-progress working-copy editor to roll back its metadata
transaction.

## Notifications

Notifications are semantic rather than preformatted text. They are suitable for
progress displays, structured logs, and tests. A callback should not call back
into the same active operation, and it should return quickly.

## Private local mirrors

For a trusted, dedicated destination you can skip revision-property hooks
without installing scripts. Open the operator-selected repository with
`repos.Open`, then pass a private view directly to `ralocal.NewSession`:

```go
root := repo.URL()
dst, err := ralocal.NewSession(repo.WithRevpropHooks(false, false), root, root)
if err != nil {
    return err
}
defer dst.Close()
dst.SetUser(mirrorUser)
// Set any required destination access rules with dst.SetAuthz.
m := svnsync.Mirror{Source: src, Destination: dst}
// On a new destination call m.Init(ctx, false) once, then m.Sync(ctx).
```

`WithRevpropHooks(pre, post)` copies the view. Both flags normally default to
true: a missing pre-hook denies the change. Setting pre to false skips **even
an installed veto**. Setting post to false suppresses notification; otherwise
a post-hook failure is reported after the change has been stored. These flags
affect all revision properties, not just sync metadata. Never share this view
with a server or a shared repository registry. Opening the same URL does not
inherit the flags.

Access checks, expected-old-value checks and sync locking still apply.
`ChangeRevisionProp` now calls `ValidateWriteProp` before hooks on all views;
for example, an `svn:log` containing CR is rejected even with hooks disabled.
See Apache 1.15.0 `subversion/libsvn_repos/fs-wrap.c:378–455`.

## Streaming text and tree deltas (`delta`)

Applications that process repository dumps, custom `ra.Session` update/replay
reports, or raw `svndiff` streams directly can use package `delta` without a
working copy:

- **Streaming text deltas:** Pair `delta.SendStream` (or `delta.NewTxDeltaStream`)
  with `delta.NewSvndiffWriter` (`version` `0`, `1` for zlib, or `2` for LZ4) to
  encode bounded 100 KiB windows, and `delta.NewSvndiffReader` + `delta.Apply`
  to reconstruct and MD5-verify target streams in constant memory.
- **Editor pipelines:** Wrap any `delta.Editor` with `delta.Cancel(ctx, ed)` for
  per-operation cancellation, `delta.DepthFilter(ed, depth, target)` for scoped
  depth filtering, `delta.Compose(ed1, ed2)` for fan-out, and
  `delta.PathDriver` / `delta.PathDriverRevisions` to drive unordered relative
  paths in Subversion subtree order.
- **In-memory snapshots:** Use `delta.NewTreeBuilder` (and `TreeNode.Clone` +
  `delta.NewTreeBuilderFrom` across incremental revisions) to materialize tree
  edits in memory when disk output is unnecessary.

## Pure-Go deployment

The SQLite implementation used for WC-NG is pure Go. Validate deployment with:

```sh
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go build ./...
```

No Subversion shared library or command-line executable is required at runtime.