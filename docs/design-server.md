# Design: full Subversion server support

Status: **implemented** for core `svn://` and HTTP(S) WebDAV/DeltaV servers,
path-based `authz`, `passwd`/`htpasswd`, FSFS read caching, Windows SCM, and
`gosvnsync` (Phases P1–P5 and core P7); **proposed** for `gosvnadmin` (P0) and
enterprise authentication/authorization (P6, specified in
[design-auth.md](./design-auth.md)). Supersedes the `Server implementations
(svnserve, mod_dav_svn)` non-goal in [DESIGN.md](../DESIGN.md) §1.2.

This document specifies go-svn's pure-Go Subversion **servers** — an
`svnserve`-compatible `svn://` / `svn+ssh://` daemon (`cmd/gosvnserve`), a
`mod_dav_svn`-compatible HTTP(S) server (`cmd/gosvn-httpd`), repository
mirroring (`cmd/gosvnsync`), and `svnadmin`-class administration tooling —
recording what is implemented today and what remains planned.

Companion document: [design-auth.md](./design-auth.md) (client and server
Kerberos/GSSAPI/SSPI/PKINIT via `gokrb5/v9`, Active Directory authentication
and `authz` group authorization via `adbind/ad`, AD CS TLS enrollment and CRL
verification via `adbind/pki`, Microsoft Entra ID OIDC, and OpenPubkey SSH).

---

## 1. Goals and non-goals

### 1.1 Goals

* **G1 Drop-in for the reference servers on FSFS repositories.** A repository
  created or served by go-svn is byte-compatible with `svnadmin`, `svnserve`,
  and `mod_dav_svn` (formats 6–8 for write, 1–8 for read). Both server
  families can serve the same repository directory concurrently with go-svn
  because FSFS locking already follows APR's `fcntl` semantics.
* **G2 Protocol fidelity.** Reference clients 1.6–1.15 (`svn`, `svnsync`,
  `svnrdump`, TortoiseSVN, IDE plug-ins) work unchanged over `svn://`,
  `svn+ssh://` (both external `sshd` `-t` mode and native self-terminated SSHD
  mode), and `http(s)://` (HTTPv2 plus the HTTPv1 read paths the client already
  relies on for discovery).
* **G3 Configuration compatibility.** `conf/svnserve.conf`, `conf/passwd`,
  `conf/authz`, `conf/hooks-env`, and the hook scripts are honoured as the
  reference server honours them. HTTP deployments use a small go-svn config
  (there is no Apache to read directives from) but the authz/passwd file
  formats are identical.
* **G4 Pure Go, single static binary**, `CGO_ENABLED=0`, cross-compiles to all
  platforms the client supports (including Windows and `windows/arm64`), with
  **compile-time feature selection** (`-tags gosvn_no_*`) so operators can build
  minimal binaries (e.g. an SSHD-free `gosvnserve` or an AD-free `gosvn-httpd`).
* **G5 Operable as a native OS service.** Structured access logs, metrics hooks,
  graceful shutdown, hot reload of authz/passwd/keys/certs, request limits, TLS
  and SSH termination without an external proxy or system `sshd`, and native OS
  service integration (`systemd` on Linux, Windows Service Control Manager, and
  `launchd` on macOS) for **both** `gosvnserve` and `gosvn-httpd`.
* **G6 Administration.** `svnadmin` parity for the commands operators use
  daily: `create`, `dump`, `load`, `verify`, `pack`, `hotcopy`, `lslocks`,
  `rmlocks`, `lstxns`, `rmtxns`, `setrevprop`, `setlog`, `setuuid`, `info`,
  `recover`, `upgrade`.

### 1.2 Non-goals

* BDB and FSX back-ends. FSFS only (as for `file://`).
* Being an Apache module or parsing `httpd.conf` directives. go-svn provides
  its own HTTP server; a mapping table of `SVN*` directives to go-svn options is
  documented for migration.
* Generic WebDAV interoperability (mounting repositories as network drives,
  `SVNAutoversioning`, DeltaV for non-Subversion clients). Only what Subversion
  clients send is accepted; other methods get `405`.
* HTTPv1 **commit** acceptance (`MKACTIVITY`/`CHECKOUT` state machine). Pre-1.7
  clients can read; they cannot commit. Mirrors the client-side decision in
  `DESIGN.md` §1.4.
* Write-through proxying (`SVNMasterURI`), multi-master, or distributed
  locking. Replication is handled by `svnsync` / `cmd/gosvnsync` (implemented),
  which needs no server support beyond `pre-revprop-change`.
* SQL user stores. Users come from `passwd`, `htpasswd` files, client
  certificates, Kerberos principals, Active Directory, OIDC/Entra ID,
  OpenPubkey SSH tunnels (see [design-auth.md](./design-auth.md)), or an
  embedder-supplied hook (`dav.Handler.User` / `server` authenticators).
* Mutable Web UI / forge features (issue tracker, code review, web-based
  commits or lock edits). `gosvn-httpd` provides an optional, strictly
  **read-only** server-rendered repository browser (`server/webui`, §6.11,
  compile-time removable with `-tags gosvn_no_webui`), replacing deprecated
  browser-side `SVNIndexXSLT`.

---

## 2. Implemented foundation and server components

| Layer | Package | Implemented capabilities | Notes |
|-------|---------|--------------------------|-------|
| Storage & cache | `fs`, `fs/fsfs`, `internal/cacheflags` | `fs.FS` (`BeginTxn`, `OpenTxn`, `ListTxns`, `ChangeRevisionProp`, locks), `fs.Root`, `fs.TxnRoot`, `Commit` with APR-compatible `db/write-lock`, `fsfs.Cache` (txdeltas, fulltexts, revprops, nodeprops, block-read), `fsfs.FS.Verify` (L2P/P2L logical index verification), optional `rep-cache.db` | Read formats 1–8; write 6–8; `Create` defaults to format 8 |
| Repository | `repos` | `Create/Open/OpenWithOptions`, `GetCommitEditor` (`start-commit`, `pre-commit`, `post-commit`), `ChangeRevisionProp` (`WithRevpropHooks`), `Lock/Unlock` (lock hooks), `RunHook` + `hooks-env`, authz-aware `Log`/`GetLocations`/`GetLocationSegments`/`GetMergeinfo`, `Dump`, `Load` | Shared by `file://`, `gosvnserve`, and `gosvn-httpd` |
| Local RA & authz | `ra/ralocal` | Full `ra.Session` over `repos` with `SetUser` and `SetAuthz(AuthzFunc)` enforcing path-based read/write/recursive rules, log changed-path redaction, and `absent-dir`/`absent-file` report filtering | Single authorization choke-point for all front-ends |
| Wire codecs | `rasvn`, `radav`, `radav/davxml`, `delta` | Bounded `rasvn.Reader`/`Writer` (`DecodeLimited`), bidirectional wire editors, shared WebDAV XML types (`radav/davxml`), svndiff0/1/2 + xdelta | Symmetric client/server codecs |
| Server core | `server` | `Locator` (`svnserve -r` + `--virtual-host` + Windows/symlink safety), `OpenPooledRepository` & `DefaultCache` (`RLIMIT_NOFILE`-bounded sharded lease-counted repository pool with `EMFILE`/`ENFILE` idle reclamation and `format`/`db/fs-type`/`db/format`/`db/uuid`/`db/fsfs.conf` inode+mtime validation), `LoadRepoConfig` (`svnserve.conf`), `LoadAuthzFile` (disk and in-repo `^/` / `file://` rules), generic SHA-256 + mtime singleflight `configPool` | Per-connection / per-request zero-downtime config reload & warm FSFS handle reuse |
| Path authz | `server/authz` | Port of Subversion 1.15.0 `libsvn_repos/authz*.c`: `[groups]`, `groups-db`, `[aliases]`, `[/path]`, `[repo:/path]`, `[:glob:...]`, `$authenticated`, `$anonymous`, `*`, `~` negation, `globalRights` fast-path, 256-entry singleflight `filteredTree` LRU | Fail-closed on syntax or load errors |
| User databases | `server/userdb` | `svnserve` `[users]` plaintext DB + constant-time `VerifyCRAMResponse`; `HTPasswdFile` supporting bcrypt (`$2a$`, `$2b$`, `$2y$`), APR1-MD5 (`$apr1$`), and `{SHA}` | Auto-reloading verifier in `gosvn-httpd` |
| `svn://` server | `server/svnproto`, `cmd/gosvnserve` | Full read/write `ra_svn` v2 server, `ANONYMOUS`/`EXTERNAL`/`CRAM-MD5`, step-up `mustHaveAccess`, `-d`/`-i`/`-t`/`-X` + Windows SCM `--service`, connection/size/timeout/auth-attempt guards, structured command logging | Compatible with `svn` 1.6–1.15, `svnsync`, `svnrdump` |
| HTTP(S) server | `server/dav`, `cmd/gosvn-httpd` | Full `!svn/` HTTPv2 read/write + HTTPv1 read surface, bulk & skelta `update-report`, all read `REPORT`s, `LOCK`/`UNLOCK` + `If:`, `AccessPolicy` (`SatisfyAny`, `NoAuthWhenAnonymousAllowed`, `Lowercase`, `GroupFallback`, header rules), `DenyRecursiveRoot`, `ListParentPath`, multi-location JSON mounts & redirects, TLS/HTTP2 | See [cmd/gosvn-httpd/README.md](../cmd/gosvn-httpd/README.md) |
| Replication | `svnsync`, `cmd/gosvnsync` | `init`, `sync`, `copy-revprops` over any `ra.Session` (including private local mirrors via `WithRevpropHooks`) | Replaces server-side write-through proxying |

---

## 3. Remaining gaps (proposed)

| Area | Remaining work | Phase / Spec |
|------|----------------|--------------|
| Admin CLI & full repo ops | `admin` package and `cmd/gosvnadmin`: full tree/checksum/rep-cache `Verify` (extending `fsfs.FS.Verify`), `Pack` (revs + revprops), `Hotcopy`, `Upgrade` (6/7→8), `Recover`, `ListTxns`/`RemoveTxns`, `ListLocks`/`RemoveLocks`, `SetUUID`, `Info` | **P0** (§6.4) |
| Kerberos / GSSAPI / SPNEGO acceptors | `[sasl] use-sasl = true` (`min-encryption`/`max-encryption`) in `server/config.go` + `server/svnproto` SASL `GSSAPI` (RFC 4752 layers); HTTP `Negotiate` acceptor in `server/dav`; multi-SPN reloading keytab + `service.Cache` replay protection via `github.com/otuschhoff/gokrb5/v9` | **P6** ([design-auth.md](./design-auth.md) §7) |
| Active Directory & external group `authz` | `server/ad` (`github.com/otuschhoff/adbind/ad`): site-aware DC/GC pool, PAC + `ReadTokenGroups` / `1.2.840.113556.1.4.1941` group resolution, `authz.Subject{User, Groups}` supporting `ad:...` and `entra:...` groups on repos and subpaths, optional HTTPS `Basic` KRB5 preauth fallback | **P6** ([design-auth.md](./design-auth.md) §7–§8) |
| Enterprise PKI, CRL & strong mTLS | `server/ad/pki` (`github.com/otuschhoff/adbind/pki`): AD CS `MS-WCCE`/`MS-ICPR`/`MS-XCEP` TLS server cert auto-enrollment & hot-swap renewal, base + delta CRL revocation verifier, KB5014754 strong client-cert-to-AD principal mapping (`1.3.6.1.4.1.311.25.2`, `altSecurityIdentities`, `NTAuth`), standalone `--tls-client-ca` | **P6** ([design-auth.md](./design-auth.md) §9) |
| Cloud / federated SSO (`Entra ID`, `opkssh`) | `server/oidc` (Microsoft Entra ID v2.0 `Bearer` + `Basic` JWT/PAT bridge + Graph group overage) and `server/opkssh` (`gosvnserve opkssh-verify` `AuthorizedKeysCommand` helper + `--tunnel-groups` + optional `--listen-ssh`) | **P6** ([design-auth.md](./design-auth.md) §10) |
| Native SSHD mode (`gosvnserve`) | `server/sshd`: self-terminated in-process SSH server (`golang.org/x/crypto/ssh`) for `svn+ssh://` without OS user accounts or system `sshd`, bridging `exec "svnserve -t"` channels directly to `svnproto.Server.ServeConn` with public-key/CA, `opkssh`, `gssapi-with-mic`, and opt-in password auth | **P6 / P7** (§6.7, [design-auth.md](./design-auth.md) §10.1) |
| Native OS services (both servers) | `internal/osservice`: shared `systemd` (`sd_notify`, watchdog, `LISTEN_FDS` socket activation), Windows SCM (`--service` on **both** `gosvnserve` and `gosvn-httpd`, Event Log), and macOS `launchd` (`LaunchDaemon`/`LaunchAgent` lifecycle + plist templates) | **P7** (§6.8) |
| Compile-time feature tags | `gosvn_no_*` build tags (`gosvn_no_sshd`, `gosvn_no_ad`, `gosvn_no_pki`, `gosvn_no_krb5`, `gosvn_no_oidc`, `gosvn_no_opkssh`, `gosvn_no_pkcs12`, `gosvn_no_osservice`, alongside existing `gosvn_no_modernc`) + CI tag-matrix verification | **P6 / P7** (§6.9) |
| Graceful config reload & preflight verification | Atomic build-validate-swap `SIGHUP` / SCM `ParamChange` reload (locations, `svnserve.conf`, `authz`, `passwd`/`htpasswd`, TLS certs/CAs/CRLs, SSH keys/CA/KRL, keytabs, AD/OIDC configs) plus `--check-config` (offline syntax/schema) and `--verify-config` (live repo/authz/backend loadability preflight) on **both** servers | **P7** (§7.3–§7.4) |
| Native logging & direct syslog | `internal/serverlog`: shared `slog` sinks for `gosvnserve` & `gosvn-httpd` — file (with `SIGHUP` reopen for `logrotate`), JSON/text/Apache `svn` formats, native Linux `systemd` journal (`/run/systemd/journal/socket`), Windows Event Log, macOS `launchd`/local syslog, and optional direct RFC 5424/3164 syslog (`unix`/`udp`/`tcp`/`tls`, `!gosvn_no_syslog`) | **P7** (§6.10) |
| Read-only Web UI (`server/webui`) | Pure-Go (`html/template` + `embed.FS`, zero external JS/CDN) read-only repository browser for `gosvn-httpd` replacing deprecated `SVNIndexXSLT`: directory tree with breadcrumbs/revision picker, commit/log pane, commit & range diff viewer (`internal/diff`), file/blame viewer, authz-filtered via `ralocal.Session`, compile-time removable (`-tags gosvn_no_webui`) | **P7** (§6.11) |
| Operational polish | Optional HTTP `Digest` (`htdigest`), metrics hook (`server/ops`), abandoned DAV transaction TTL sweep | **P7** |

---

## 4. Architecture

```mermaid
flowchart TB
  subgraph binaries["Binaries (cmd/)"]
    svnserve[cmd/gosvnserve]
    httpd[cmd/gosvn-httpd]
    sync[cmd/gosvnsync]
    admin["cmd/gosvnadmin (proposed P0)"]
  end
  subgraph server_core["Server packages (implemented)"]
    core["server<br/>Locator, RepoConfig, LoadAuthzFile, configPool"]
    authz["server/authz<br/>Authz parser + filteredTree LRU"]
    users["server/userdb<br/>passwd (CRAM-MD5), htpasswd (bcrypt/$apr1$/{SHA})"]
    svnp["server/svnproto<br/>ra_svn Server + command handlers"]
    davp["server/dav<br/>WebDAV/DeltaV HTTPv2 Handler + AccessPolicy"]
    cflags["internal/cacheflags"]
  end
  subgraph auth_ext["Optional extensions (proposed P6/P7, compile-time gated via gosvn_no_*)"]
    sshd["server/sshd (x/crypto/ssh)"]
    krb["auth/kerberos (gokrb5/v9)"]
    ad["server/ad + server/ad/pki (adbind)"]
    oidc["server/oidc + server/opkssh"]
    ossvc["internal/osservice (systemd/SCM/launchd)"]
  end
  subgraph storage["Storage, RA & codecs (implemented)"]
    ralocal["ra/ralocal (SetUser + SetAuthz)"]
    repos[repos]
    fsfs["fs/fsfs + Cache"]
    rasvn[rasvn]
    davxml[radav/davxml]
    delta[delta]
    adminpkg["admin (proposed P0)"]
  end

  svnserve --> svnp & cflags
  httpd --> davp & cflags
  svnserve & httpd -. optional .-> ossvc
  svnserve -. optional .-> sshd
  sshd --> svnp
  admin --> adminpkg --> repos
  svnp & davp --> core & authz & users & ralocal & delta
  svnp --> rasvn
  davp --> davxml
  ralocal --> repos --> fsfs
  krb & ad & oidc -. plug into .-> core & authz & svnp & davp & sshd
```

Design rules:

1. **One request model, two codecs.** Both protocol front-ends (`server/svnproto`
   and `server/dav`) translate wire requests into calls on a `*ralocal.Session`
   opened for the located repository. Handlers do not bypass `repos` or
   `ralocal` for versioned operations.
2. **Authz is enforced in `ralocal.Session`.** Front-ends configure
   `session.SetUser(user)` and `session.SetAuthz(allowed)` backed by
   `server/authz.Authz`. `ralocal` and `repos` check path arguments, filter
   `GetDir`/`List`/`Log` changed-paths, redact revision metadata on partially
   unreadable revisions, and emit `absent-dir`/`absent-file` during
   update/switch/status/diff reports.
3. **Protocol packages share wire codecs with clients.** `server/svnproto` uses
   `rasvn.Reader`/`Writer` and tuple patterns; `server/dav` shares XML types in
   `radav/davxml`.
4. **Hooks, locks, and commits go through `repos`.** `file://`, `svn://`, and
   `http(s)://` commits take the same APR-compatible `db/write-lock` and run
   the same hook pipeline.
5. **Enterprise auth, SSHD, and OS-service features stay isolated and
   compile-time optional.** `server`, `server/authz`, `server/svnproto`, and
   `server/dav` stay stdlib-only. Optional subsystems (`server/sshd`,
   `auth/kerberos`, `server/ad`, `server/ad/pki`, `server/oidc`,
   `server/opkssh`, `internal/osservice`) are wired into `cmd/` through paired
   build-tagged files (`!gosvn_no_<feature>` / `gosvn_no_<feature>`, §6.9) so
   excluded features are never imported or linked.

---

## 5. Package layout

```
server/                      # Implemented core (+ P6 authn.go interfaces)
├── server.go                # Locator, Location (svnserve -r, --virtual-host)
├── config.go                # RepoConfig, LoadRepoConfig, LoadAuthzFile (^/ & disk), configPool
├── authn.go                 # (P6) Principal, GSSAcceptor, CertAuthenticator, BearerAuthenticator, GroupResolver
├── authz/                   # Implemented Subversion 1.15.0 authz engine (+ P6 Subject/external groups)
│   ├── model.go             # Authz, acl, ace, globalRights (+ P6 Subject, ext globalRights)
│   ├── parse.go             # Parse (+ P6 ParseWithOptions for ad:/entra:/entra-role:)
│   ├── rule.go              # path segment & glob pattern compilation
│   ├── check.go             # Check (+ P6 CheckSubject), 256-entry singleflight filteredTree LRU
│   └── stream.go            # line/section reader
├── userdb/                  # Implemented file-backed user verifiers
│   ├── userdb.go            # svnserve [users] DB + CRAM-MD5 Challenge/VerifyCRAMResponse
│   └── htpasswd.go          # HTPasswdFile ($2a$/$2b$/$2y$ bcrypt, $apr1$, {SHA})
├── svnproto/                # Implemented ra_svn server (+ P6 SASL GSSAPI)
│   ├── server.go            # Server.Serve, ServeConn, timedConn deadlines, connection slots
│   ├── protocol.go          # tuple framing, failure chains, structured slog events
│   ├── auth.go              # ANONYMOUS, EXTERNAL, CRAM-MD5, mustHaveAccess (+ P6 GSSAPI)
│   ├── catalog.go           # command dispatch table
│   ├── read.go              # stat, check-path, get-file, get-dir, list, mergeinfo, iprops
│   ├── history.go           # log, locations, location-segments, file-revs, dated/deleted-rev
│   ├── report.go            # reporter + server-driven update/switch/status/diff wire editor
│   ├── replay.go            # replay, replay-range
│   ├── commit.go            # pipelined commit ingestion → repos commit editor + revprops
│   └── lock.go              # lock, lock-many, unlock, unlock-many, get-lock, get-locks
├── dav/                     # Implemented mod_dav_svn-compatible HTTPv1/v2 handler (+ P6 auth)
│   ├── handler.go           # Handler, !svn/ resource router, request limits
│   ├── access.go            # AccessPolicy (Basic, SatisfyAny, Lowercase, GroupFallback; + P6 Negotiate/Bearer/mTLS)
│   ├── props.go             # OPTIONS capabilities & PROPFIND (bc/rvr/vcc/bln/rev/txn)
│   ├── get.go               # GET/HEAD file contents, svndiff delta base, HTML/XSLT listings
│   ├── report.go            # log, locations, segments, dated-rev, file-revs, locks, mergeinfo, iprops, list
│   ├── update.go            # update-report (bulk & skelta modes) + DenyRecursiveRoot
│   ├── replay.go            # replay-report
│   ├── write.go             # POST !svn/me create-txn, MKCOL, DELETE, COPY, MOVE, PROPPATCH
│   ├── put.go               # PUT fulltext & svndiff with MD5 base/result headers
│   ├── merge.go             # MERGE commit finalization & lock release
│   ├── patch.go             # revprop PROPPATCH
│   ├── lock.go              # LOCK, UNLOCK, If: / Lock-Token: parsing
│   └── bufpool.go           # streaming buffer pool
├── sshd/                    # (Proposed P6/P7, !gosvn_no_sshd) native in-process SSH server for svn+ssh://
│   ├── server.go            # SSH listener, host-key management, session/exec-only hardening
│   ├── auth.go              # authorized_keys, OpenSSH User CA + KRL, pluggable GSSAPI/opkssh/password hooks
│   └── channel.go           # ssh.Channel → svnproto.Server.ServeConn bridge + exit-status
├── ad/                      # (Proposed P6, !gosvn_no_ad — see design-auth.md §7–§9) adbind/ad + adbind/pki backend
├── oidc/                    # (Proposed P6, !gosvn_no_oidc — see design-auth.md §10.2) Entra ID / OIDC JWT + PAT bridge
├── opkssh/                  # (Proposed P6, !gosvn_no_opkssh — see design-auth.md §10.1) OpenPubkey SSH verifier
└── webui/                   # (Proposed P7, !gosvn_no_webui) read-only server-rendered HTML5 repository browser
    ├── handler.go           # ?view=tree|log|commit|diff|file|blame dispatcher over *ralocal.Session
    ├── diff.go              # unified & side-by-side HTML diff renderer backed by internal/diff
    ├── assets/              # embedded (embed.FS) modern light/dark CSS + minimal SVG icons
    └── templates/           # stdlib html/template views (parent index, tree+log pane, commit, diff, file, blame)
internal/
├── cacheflags/              # Implemented shared FSFS cache flags
├── serverlog/               # (Proposed P7) shared slog sinks: file/reopen, journald, Windows Event Log, direct syslog (!gosvn_no_syslog)
│   ├── log.go               # Multi-sink slog.Handler, svn/text/json formats, SIGHUP file reopen
│   ├── journal_linux.go     # Pure-Go systemd journald unixgram client (/run/systemd/journal/socket)
│   ├── eventlog_windows.go  # Windows Event Log sink (golang.org/x/sys/windows/svc/eventlog)
│   └── syslog.go            # (!gosvn_no_syslog) pure-Go RFC 5424/3164 syslog (unix/udp/tcp/tls, async bounded queue)
└── osservice/               # (Proposed P7, !gosvn_no_osservice) shared systemd / Windows SCM / macOS launchd runner
    ├── service.go           # ServiceConfig{Name, Ready, Serve, Reload, Shutdown} + signal orchestration
    ├── systemd_linux.go     # Pure-Go sd_notify (NOTIFY_SOCKET), Watchdog, LISTEN_FDS socket activation
    ├── scm_windows.go       # Shared Windows SCM runner + Event Log for gosvnserve and gosvn-httpd
    └── launchd_darwin.go    # macOS launchd foreground lifecycle + SIGHUP/SIGTERM handling
admin/                       # (Proposed P0) library behind gosvnadmin
└── verify.go, pack.go, hotcopy.go, txns.go, locks.go, revprops.go, upgrade.go, recover.go, info.go
cmd/
├── gosvnserve/              # Implemented svn:// and svn+ssh:// daemon (incl. Windows SCM --service)
├── gosvn-httpd/             # Implemented HTTP(S) server with multi-location JSON mounts & redirects
├── gosvnsync/               # Implemented svnsync-compatible mirroring CLI
└── gosvnadmin/              # (Proposed P0) svnadmin-compatible CLI
```

---

## 6. Core abstractions

### 6.1 `server` — repository location, configuration caching, and auth interfaces

Implemented in `server/server.go` and `server/config.go`:

```go
type Locator struct {
    Root           string      // Base directory (svnserve -r); required.
    VirtualHost    bool        // Prepend URL authority directory (--virtual-host).
    Cache          *fsfs.Cache // Shared FSFS read cache across located repositories.
    RepCacheDriver string      // Optional database/sql driver name for rep-cache.db.
}

type Location struct {
    Repository     *repos.Repository
    ReposRoot      string
    FSPath         string // Canonical in-repository path starting with "/".
    ReposURL       string
    AuthzReposName string // Repository name for [repo:/path] rules.
}

func (l Locator) Locate(ctx context.Context, rawURL string) (*Location, error)
func LoadRepoConfig(ctx context.Context, loc *Location, configFile string) (*RepoConfig, error)
func LoadAuthzFile(ctx context.Context, repo *repos.Repository, revision svn.Revnum, file string) (*authz.Authz, error)
```

`LoadRepoConfig` and `LoadAuthzFile` parse `svnserve.conf`, `passwd`, `authz`
(both local disk paths and in-repository `^/` or `file://` URLs), and
`groups-db` through a SHA-256 + mtime `configPool` (`maxConfigPoolEntries = 64`,
`maxConfigFileBytes = 16 MiB`) with singleflight coalescing, providing atomic
hot-reload on every connection/request without SIGHUP races.

Path authorization is enforced directly by `ralocal.Session` (`SetUser`,
`SetAuthz`) following `svnserve/serve.c` and `mod_dav_svn/authz.c`:

* Read operations require `read` on the target path; `GetDir`/`List` omit
  unreadable entries; `Log` filters unreadable changed paths and redacts
  revision properties when unreadable paths are touched (per Subversion rules).
* Reporter-driven operations emit `absent-dir`/`absent-file` for unreadable
  subtrees.
* `GetCommitEditor` requires `write` on mutated paths and `read` on copy
  sources before `pre-commit` runs; locks require `write`; `ChangeRevProp`
  requires `write` on `/`; `Replay` requires `read` across changed paths.

Proposed P6 interfaces (`Principal`, `GSSAcceptor`, `CertAuthenticator`,
`BearerAuthenticator`, `GroupResolver`) are specified in
[design-auth.md](./design-auth.md) §5.2.

### 6.2 `server/authz`

Implemented grammar and evaluator (ported from Subversion 1.15.0
`libsvn_repos/authz*.c`):

```
[groups]            name = user, @other, &alias[, ad:..., entra:..., entra-role:... (P6)]
[aliases]           alias = user
[/path]             applies to all repositories
[repo:/path]        applies to one repository
[:glob:/trunk/**]   and [repo:glob:…] wildcard rules
user | @group | &alias | $authenticated | $anonymous | * = r | rw | ""
~selector           negation
```

`(*Authz).Check(repo, path, user, required)` evaluates `globalRights` min/max
bounds first and otherwise consults a 256-entry LRU of pruned per-`(repo, user)`
segment tries (`filteredTree`), supporting `Read`, `Write`, and `Recursive`
queries. Malformed files fail closed with `svn.ErrAuthzInvalidConfig`. Proposed
P6 extensions (`Subject{User, Groups}`, `CheckSubject`, `ParseWithOptions` for
Active Directory and Entra ID groups) are detailed in
[design-auth.md](./design-auth.md) §8.

### 6.3 `server/userdb`

* `userdb.DB` (`[users] name = password`) — `svnserve` password database;
  drives constant-time CRAM-MD5 (`Challenge`, `VerifyCRAM`,
  `VerifyCRAMResponse`).
* `userdb.HTPasswdFile` — verifies `htpasswd` files containing bcrypt (`$2a$`,
  `$2b$`, `$2y$`), Apache APR1-MD5 (`$apr1$`), and legacy `{SHA}` hashes.
  `gosvn-httpd` reloads the file automatically when size or mtime changes.
* Enterprise user/credential backends (Kerberos keytabs, Active Directory via
  `adbind/ad`, mTLS client certs, Entra ID OIDC) are specified in
  [design-auth.md](./design-auth.md).

### 6.4 `admin` (proposed P0)

Library functions with progress callbacks (for `--quiet`/`-v` output):

```go
func Verify(ctx, repo *repos.Repository, opts VerifyOptions, notify func(VerifyEvent)) error
func Pack(ctx, repo, notify) error
func Hotcopy(ctx, source, destination string, opts HotcopyOptions) error   // incremental, under write-lock
func ListTxns(ctx, repo) ([]TxnInfo, error); func RemoveTxns(ctx, repo, names []string) error
func ListLocks(ctx, repo, path) ([]*svn.Lock, error); func RemoveLocks(ctx, repo, paths []string) error
func SetRevProp(ctx, repo, rev, name, value []byte, opts HookBypass) error
func SetUUID(ctx, repo, uuid string) error
func Upgrade(ctx, repo) error       // 6/7 → 8 in place; ≤5 → error telling to dump/load
func Recover(ctx, repo) error       // rebuild db/current, txn-current, min-unpacked-rev, remove stale locks
func Info(ctx, repo) (Info, error)
```

`Verify` walks every revision, re-derives and checks MD5/SHA-1 of every
representation, validates L2P/P2L indexes (formats ≥7), `changes` lists, and
rep-cache entries, and optionally replays revisions through a `TreeBuilder`
to detect tree inconsistencies (`--check-normalization`, `--keep-going`
mirrors). It is the acceptance oracle for every write path in this spec.

### 6.5 `server/svnproto`

Per connection (`svnserve/serve.c` equivalent):

1. Send greeting `( success ( 2 2 ( ANONYMOUS CRAM-MD5 EXTERNAL [GSSAPI] ) ( edit-pipeline svndiff1 accepts-svndiff2 absent-entries commit-revprops depth log-revprops atomic-revprops partial-replay inherited-props ephemeral-txnprops file-revs-reverse list svndiff2 ) ) )`.
2. Read client response; require protocol 2; record client capabilities
   (`svndiff1`/`accepts-svndiff2` select text-delta encoding for responses).
3. Locate repository from the URL (`Locator.Locate`); reply with the SASL
   auth-request `( success ( ( mech… ) realm ) )` chosen from
   `anon-access`/`auth-access`, connection kind (tunnel → `EXTERNAL` only), and
   satisfiable mechanisms; run the exchange; answer `( success ( uuid repos-url ( caps… ) ) )`.
4. Command loop: decode `( cmd ( params ) )`, emit the per-command auth
   request (empty mechanism list unless a re-auth is required because the
   command needs `write` and the connection is anonymous — reference "auth
   on demand" in `mustHaveAccess`), dispatch to the handler, encode `( success ( … ) )` or a
   `( failure ( ( code msg file line )… ) )` chain.

Handlers (`server/svnproto/catalog.go`, `read.go`, `history.go`, `report.go`,
`replay.go`, `commit.go`, `lock.go`; heavy lifting in `ra/ralocal`): `reparent`,
`get-latest-rev`, `get-dated-rev`, `change-rev-prop`, `change-rev-prop2`,
`rev-proplist`, `rev-prop`, `commit`, `get-file`, `get-dir`, `check-path`,
`stat`, `get-mergeinfo`, `update`, `switch`, `status`, `diff`, `log`,
`get-locations`, `get-location-segments`, `get-file-revs`, `lock`,
`lock-many`, `unlock`, `unlock-many`, `get-lock`, `get-locks`, `replay`,
`replay-range`, `get-deleted-rev`, `get-iprops`, `list`.

Editor over the wire:

* Reporter-based commands read `set-path/delete-path/link-path/finish-report`
  into the `ra.Reporter` from `ralocal`, then drive the **client's** editor by
  encoding `delta.Editor` calls (`server/svnproto/report.go` + `rasvn`, the mirror
  of `rasvn/editor_wire.go`), honouring `edit-pipeline` (no per-command acks)
  and the client's `svndiff` version.
* `commit` decodes incoming editor commands into `repos.GetCommitEditor`,
  validating token/path pairing with `delta.PathDriver`; `close-edit` returns
  `( success ( new-rev date author [post-commit-err] ) )`; `abort-edit` aborts the txn.

Modes (implemented in `cmd/gosvnserve`): `-d/--daemon`, `-i/--inetd`,
`-t/--tunnel` (`--tunnel-user`, plus proposed P6 `--tunnel-groups` and
`opkssh-verify`), `-X/--listen-once`, `--service` (Windows SCM), `-r/--root`,
`--virtual-host`, `-R/--read-only`, `--config-file`, `--listen-host`,
`--listen-port` (default 3690), `-6/--prefer-ipv6`, `--log-file`, `--pid-file`,
`-c/--compression` (0–9), `--max-request-size`, `--max-response-size`,
`--handshake-timeout`, `--idle-timeout`, `--write-timeout`,
`--max-auth-attempts`, `-T/--threads`, `--single-thread`, `--max-threads`, and
shared FSFS cache flags (`-M/--memory-cache-size`, `--cache-txdeltas`,
`--cache-fulltexts`, `--cache-nodeprops`, `--cache-revprops`, `--block-read`).
See [cmd/gosvnserve/README.md](../cmd/gosvnserve/README.md).

### 6.6 `server/dav`

URL namespace under a repository location (`mod_dav_svn/util.c`, `repos.c`):

| Resource | Path | Methods |
|----------|------|---------|
| public | `/<path>` | OPTIONS, PROPFIND, GET, HEAD, REPORT, LOCK, UNLOCK, POST (`create-txn`) |
| `me` | `/!svn/me` | POST create-txn / create-txn-with-props (`SVN-Skel` body) |
| `rvr` | `/!svn/rvr/<rev>/<path>` | PROPFIND, GET, REPORT |
| `rev` | `/!svn/rev/<rev>` | PROPFIND, PROPPATCH (revprops) |
| `bc`/`bln`/`vcc` | `/!svn/bc/<rev>/<path>`, `/!svn/bln/<rev>`, `/!svn/vcc/default` | PROPFIND, REPORT (HTTPv1 discovery the client uses today) |
| `txn`/`txr` | `/!svn/txn/<name>`, `/!svn/txr/<name>/<path>` | PROPFIND, PROPPATCH, PUT, MKCOL, DELETE, COPY, MOVE, MERGE |
| `vtxn`/`vtxr` | `/!svn/vtxn/<id>`, `/!svn/vtxr/<id>/<path>` | as above, client-supplied txn id (`SVN-VTxn-Name`) |

Headers advertised on OPTIONS: `SVN-Youngest-Rev`, `SVN-Repository-UUID`,
`SVN-Repository-Root`, `SVN-Me-Resource`, `SVN-Rev-Root-Stub`, `SVN-Rev-Stub`,
`SVN-Txn-Root-Stub`, `SVN-Txn-Stub`, `SVN-VTxn-Root-Stub`, `SVN-VTxn-Stub`,
`SVN-Allow-Bulk-Updates` (`On|Off|Prefer` from config), `SVN-Supported-Posts`
(`create-txn create-txn-with-props`), `SVN-Repository-MergeInfo`, `DAV:` tokens
(`1`, `2`, `version-control`, `checkout`, `working-resource`, `merge`,
`baseline`, `activity`, `version-controlled-collection`, and the
`http://subversion.tigris.org/xmlns/dav/svn/*` capability set).

REPORTs: `update-report` (bulk and skelta; `send-all`, `ignore-ancestry`,
`text-deltas`, `include-props`, `depth`), `log-report`, `dated-rev-report`,
`get-locations`, `get-location-segments`, `file-revs-report`, `replay-report`,
`mergeinfo-report`, `inherited-props-report`, `get-deleted-rev-report`,
`get-locks-report`, `list-report`. Responses stream via `http.Flusher`; text
deltas are base64 svndiff (version chosen from `Accept-Encoding: svndiff1`
and the `X-SVN-…` capability headers the client sends).

HTTPv2 commit: `POST /!svn/me` → `201` with `SVN-Txn-Name`; `PUT`/`MKCOL`/
`DELETE`/`COPY`/`MOVE`/`PROPPATCH` mutate the `fs.TxnRoot` (PUT bodies may be
svndiff with `Content-Type: application/vnd.svn-svndiff` and
`X-SVN-Base-Fulltext-MD5`/`X-SVN-Result-Fulltext-MD5` checks); `MERGE` on the
repository root with `X-SVN-Options: release-locks|keep-locks` runs
`Transaction.Commit` via `repos` (hooks included) and returns the
`<D:merge-response>` the client already parses (`commit_test.go`). Abandoned
txns are garbage-collected after a configurable idle time.

Locks: `LOCK` with `<D:lockinfo>`, `X-SVN-Options: lock-steal|lock-break`,
`X-SVN-Version-Name`; `UNLOCK` with `Lock-Token:`; `If:` header parsing for
PUT/DELETE/MERGE (`<url> (<token>)` lists) mapped to `lockTokens` for commit.

Errors: `<D:error xmlns:S="svn:"><S:error/><m:human-readable errcode="…">…`
bodies with the status mapping from `mod_dav_svn/util.c`
(e.g. `ErrFSOutOfDate` → 409, `ErrRANotAuthorized` → 401/403, `ErrFSNotFound` → 404).

Authentication: Basic acceptor (`AccessPolicy` with `SatisfyAny`,
`NoAuthWhenAnonymousAllowed`, `Lowercase`, `GroupFallback`, and header checks)
or custom middleware via `Handler.User`, plus proposed P6 `Negotiate`
(`gokrb5/v9`), Active Directory (`adbind/ad`), mTLS with CRL & KB5014754 AD
principal mapping (`adbind/pki` + `adtls`), and Microsoft Entra ID `Bearer` /
`Basic` JWT bridge ([design-auth.md](./design-auth.md) §7–§10).

### 6.7 `server/sshd` — native SSHD mode for `gosvnserve` (proposed, `!gosvn_no_sshd`)

Just as `gosvn-httpd` terminates HTTPS directly without Apache, `gosvnserve`
can terminate `svn+ssh://` directly in-process via `server/sshd` (built on
`golang.org/x/crypto/ssh`, already in `go.mod`, `CGO_ENABLED=0`). This
eliminates system `sshd`, OS user accounts, `authorized_keys` wrapper scripts,
and per-connection `os/exec` forks — making `svn+ssh://` first-class in
containers, appliances, macOS, and Windows.

* **Listener modes**:
  * **SSH-only**: `gosvnserve --ssh --listen-ssh :2222 --ssh-host-key /etc/gosvn/ssh_host_ed25519_key -r /srv/svn`
  * **Dual-stack**: `gosvnserve -d --listen-port 3690 --listen-ssh :2222 --ssh-host-key ... -r /srv/svn` (shares the same `svnproto.Server`, `fsfs.Cache`, `configPool`, and `MaxConnections` budget).
  * Accepts multiple `--ssh-host-key` files (Ed25519, ECDSA, RSA; `0600`
    permission check on Unix) or an `--ssh-host-key-dir` with optional
    first-run Ed25519 host key generation.
* **Subversion-only SSH hardening**:
  * Accepts only `"session"` channels; rejects `"direct-tcpip"`,
    `"forwarded-tcpip"`, `"tun@openssh.com"`, and all port/agent/X11
    forwarding, PTY (`pty-req`), interactive `shell`, and `subsystem` (`sftp`)
    requests.
  * Accepts only `"exec"` requests whose command matches Subversion's tunnel
    invocation (`svnserve -t` or a configured command alias). Any
    client-supplied `--tunnel-user`, `-r`, or extra flags in the SSH `exec`
    payload are rejected — the identity comes strictly from SSH userauth.
  * Enforces `HandshakeTimeout` (TCP accept through SSH userauth),
    `IdleTimeout`, `WriteTimeout`, `MaxAuthAttempts`, and `MaxConnections`
    before handing the `ssh.Channel` directly to `svnproto.Server.ServeConn`
    as a trusted tunnel (`EXTERNAL`) connection carrying the verified
    `server.Principal` (`Username` + `Groups`).
  * Emits SSH `"exit-status"` (`0` on clean disconnect, `1` on protocol/authz
    error) and closes the channel cleanly on completion or server shutdown.
* **Authentication plug-ins** (specified in detail in
  [design-auth.md](./design-auth.md) §10.1):
  1. Static `authorized_keys` (mapping public keys to SVN usernames and
     optional groups) and OpenSSH User CA certificates (`TrustedUserCAKeys` +
     KRL revocation list), with optional AD `GroupResolver` enrichment.
  2. OpenPubkey SSH (`opkssh`) `openpubkey-pkt` certificates (`!gosvn_no_opkssh`).
  3. Kerberos `gssapi-with-mic` (RFC 4462, `!gosvn_no_krb5`) reusing
     `server.GSSAcceptor` (`host/<fqdn>`) and PAC group extraction.
  4. Opt-in SSH `password` authentication (`userdb` or AD Kerberos preauth +
     keytab verification; disabled by default).

### 6.8 `internal/osservice` — native OS service support (proposed P7, `!gosvn_no_osservice`)

Both `cmd/gosvnserve` and `cmd/gosvn-httpd` share `internal/osservice`, a
pure-Go (`CGO_ENABLED=0`) service-lifecycle wrapper with zero third-party
daemon dependencies:

```go
type Config struct {
    Name     string                                 // e.g. "gosvnserve" / "svnserve", "gosvn-httpd"
    Serve    func(ctx context.Context, ready func(status string)) error
    Reload   func(ctx context.Context) error        // optional SIGHUP / SCM ParamChange hook
    Shutdown time.Duration                          // graceful drain budget (default 10s)
    Logger   *slog.Logger
}
```

| Platform | Service manager | Capabilities |
|----------|-----------------|--------------|
| **Linux** | `systemd` (`Type=notify`) | Pure-Go `sd_notify` over `$NOTIFY_SOCKET` (abstract `@` and filesystem `unixgram` sockets, no `libsystemd`/cgo): emits `READY=1` after listeners/TLS/keytab bind, `STATUS=...`, `RELOADING=1`, `STOPPING=1`, and periodic `WATCHDOG=1` when `WATCHDOG_USEC` is set. Supports **`LISTEN_FDS` / `LISTEN_PID` socket activation** (`net.FileListener`) so non-root services can bind privileged ports (`:22`, `:443`, `:3690`). `SIGTERM`/`SIGINT` triggers graceful drain; `SIGHUP` invokes `Reload` (reloading keytabs, TLS certs, host keys, and config pools). Reference `.service` unit files ship with hardening (`DynamicUser`, `ProtectSystem=strict`, `NoNewPrivileges`). |
| **Windows** | Service Control Manager (SCM) | Extracts the existing `cmd/gosvnserve/service_windows.go` runner into `internal/osservice` so **both** `gosvnserve --service` and `gosvn-httpd --service` (with optional `--service-name`) run as native Windows services via `golang.org/x/sys/windows/svc`. Reports `StartPending` → `Running` (accepting `svc.Stop`, `svc.Shutdown`, `svc.Interrogate`, and `svc.ParamChange` for reload) → `StopPending` → `Stopped`, and routes startup/runtime errors to the Windows Event Log (`windows/svc/eventlog`) when detached from a console. |
| **macOS** | `launchd` (`LaunchDaemon` / `LaunchAgent`) | Native foreground lifecycle (`KeepAlive`, `RunAtLoad`, `ProcessType=Background`) with clean `SIGTERM` graceful drain within `ExitTimeOut`, `SIGHUP` reload, and structured `slog` output compatible with `StandardOutPath`/`StandardErrorPath` and unified logging. Ships reference `com.gosvn.svnserve.plist` and `com.gosvn.httpd.plist` templates (with `UserName`, `WorkingDirectory`, `SoftResourceLimits`/`NumberOfFiles`, and `ThrottleInterval`). Stays strictly `CGO_ENABLED=0` (no cgo `launch_activate_socket` bindings). |

When run interactively in a terminal (outside SCM / without `NOTIFY_SOCKET`),
`internal/osservice` degrades transparently to standard foreground signal
handling (`SIGINT`/`SIGTERM`/`SIGHUP`).

### 6.9 Compile-time feature selection (`gosvn_no_*` build tags)

Following the repository's existing `gosvn_no_modernc` convention
(`wc/driver_modernc.go`, `fs/fsfs/repcache_modernc.go`), every heavy or
optional subsystem is gated behind opt-out Go build tags so operators and
embedders can strip unwanted protocols, auth backends, or dependencies at
compile time.

| Build tag | Excluded package(s) / dependency | Affected binaries | Behaviour when set |
|-----------|----------------------------------|-------------------|--------------------|
| `gosvn_no_sshd` | `server/sshd` (native SSH server) | `gosvnserve` | Removes `--ssh` / `--listen-ssh`; `svn://` and external `sshd` `-t` tunnel mode remain |
| `gosvn_no_ad` | `server/ad`, `adbind/ad` (implies `gosvn_no_pki`) | `gosvnserve`, `gosvn-httpd` | Removes Active Directory LDAP/DNS/`tokenGroups`/`adtls` backend; standalone keytab Kerberos, mTLS, OIDC, and file user DBs remain |
| `gosvn_no_pki` | `server/ad/pki`, `adbind/pki` (+ `go-msrpc`) | `gosvn-httpd`, `gosvnserve` | Removes AD CS `MS-WCCE`/`MS-ICPR`/`MS-XCEP` auto-enrollment & RPC CRLs while keeping `server/ad` Kerberos/LDAP/HTTP+LDAP CRLs |
| `gosvn_no_krb5` | `auth/kerberos`, `gokrb5/v9`, `sspi` (implies `gosvn_no_ad`, `gosvn_no_pki`) | `gosvn`, `gosvnserve`, `gosvn-httpd` | Removes all Kerberos/GSSAPI/SPNEGO/SSPI/PKINIT client & server support |
| `gosvn_no_oidc` | `auth/oidc`, `server/oidc` | `gosvn`, `gosvn-httpd` | Removes Microsoft Entra ID / OAuth 2.0 `Bearer`, PKCE/Device Code, and `Basic` JWT/PAT bridge |
| `gosvn_no_opkssh` | `server/opkssh`, `openpubkey/openpubkey` | `gosvnserve` | Removes `opkssh-verify` and native SSHD `openpubkey-pkt` auth; standard SSH keys/CAs in `server/sshd` remain |
| `gosvn_no_pkcs12` | `software.sslmate.com/src/go-pkcs12` in `auth/tlsid` | `gosvn` | Keeps stdlib PEM client certs; PKCS#12 `.p12`/`.pfx` files fail with an explicit build-tag error |
| `gosvn_no_osservice` | `internal/osservice` (`systemd`/SCM hooks) | `gosvnserve`, `gosvn-httpd` | Foreground-only signal handling (useful for minimal scratch containers) |
| `gosvn_no_syslog` | `internal/serverlog` direct syslog client (`RFC 5424`/`3164`, `unix`/`udp`/`tcp`/`tls`) | `gosvnserve`, `gosvn-httpd` | Keeps file/`stderr` and native OS logging (`journald`/Event Log); `--log-syslog` fails fast with build-tag diagnostic |
| `gosvn_no_webui` | `server/webui` (read-only HTML5 repository browser, commit/log pane, diff/file/blame viewer) | `gosvn-httpd` | Falls back to minimal HTML5 directory `GET` listing; `--web-ui` fails fast with build-tag diagnostic |
| `gosvn_no_modernc` | `modernc.org/sqlite` *(already implemented)* | `gosvn`, `gosvnserve`, `gosvn-httpd` | Omits embedded pure-Go SQLite (`rep-cache.db` disabled unless another `database/sql` driver is registered) |

**Wiring pattern and UX**:

* Each optional feature lives behind a pair of small wiring files in `cmd/`:
  `feature_<name>_enabled.go` (`//go:build !gosvn_no_<name>`) and
  `feature_<name>_disabled.go` (`//go:build gosvn_no_<name>`).
* Cascading constraints are expressed directly in build tags (for example,
  `//go:build !gosvn_no_ad && !gosvn_no_krb5` and
  `//go:build !gosvn_no_pki && !gosvn_no_ad && !gosvn_no_krb5`), so any
  combination of tags compiles without errors.
* Passing a CLI flag or JSON config block for a compiled-out feature fails
  fast at startup with a clear diagnostic naming the tag (e.g.
  `gosvn-httpd: Active Directory support is disabled in this build (compiled with gosvn_no_ad)`).
* `gosvnserve --version -v`, `gosvn-httpd --version -v`, and `gosvn --version -v`
  print the compiled-in feature list for operational auditability.

Example targeted builds:

```sh
# SSHD-free gosvnserve
CGO_ENABLED=0 go build -tags gosvn_no_sshd ./cmd/gosvnserve

# AD-free gosvn-httpd (keeps standalone Kerberos, mTLS, OIDC, htpasswd)
CGO_ENABLED=0 go build -tags gosvn_no_ad ./cmd/gosvn-httpd

# AD-enabled gosvn-httpd without AD CS RPC / go-msrpc
CGO_ENABLED=0 go build -tags gosvn_no_pki ./cmd/gosvn-httpd

# Minimal stdlib-only gosvnserve (svn:// + passwd + authz + FSFS only)
CGO_ENABLED=0 go build -tags 'gosvn_no_sshd,gosvn_no_krb5,gosvn_no_opkssh,gosvn_no_modernc' ./cmd/gosvnserve
```

### 6.10 `internal/serverlog` — native OS logging and direct syslog (proposed P7)

Both `gosvnserve` and `gosvn-httpd` use a shared `log/slog`-based logging
package (`internal/serverlog`, pure Go, `CGO_ENABLED=0`) supporting native OS
logging facilities, Apache-compatible file logs, structured JSON/text output,
and optional direct syslog forwarding (compile-time removable with
`-tags gosvn_no_syslog`). Multiple sinks can be active simultaneously (e.g.
local `--log-file` plus remote TLS syslog for SIEM ingestion).

| Sink (`--log-sink`) | Platforms | Details |
|---------------------|-----------|---------|
| `stderr` / `file` (`--log-file`) | All | Default interactive/file sink. Supports `--log-format=svn` (preserving `gosvnserve`'s existing `PID UTC host user repo cmd\|ERR` format in `cmd/gosvnserve/log.go`), `text`, and `json`. File sinks reopen atomically on `SIGHUP` / Windows SCM `ParamChange` so external `logrotate` works without `copytruncate`. |
| `journald` | Linux (`systemd`) | Pure-Go `unixgram` writer to `/run/systemd/journal/socket` (no `libsystemd`/cgo) emitting structured journal fields (`MESSAGE`, `PRIORITY`, `SYSLOG_IDENTIFIER`, `SVN_USER`, `SVN_REPO`, `SVN_METHOD`, `AUTH_METHOD`, `APR_ERR`), or `<N>` priority-prefixed `stderr` lines when `JOURNAL_STREAM` is detected. |
| `eventlog` | Windows | Native Windows Event Log writer via `golang.org/x/sys/windows/svc/eventlog` (already in `go.mod`, no cgo) mapping `slog.Level` to Information/Warning/Error events; enabled automatically under `--service` when no `--log-file` is set. |
| `launchd` / local syslog | macOS | Structured `stderr` (`StandardOutPath`/`StandardErrorPath` in `launchd` plist) or local `/var/run/syslog` Unix socket (`CGO_ENABLED=0`, no cgo `os_log` bindings). |
| `syslog` (`--log-syslog <uri>`, `!gosvn_no_syslog`) | All (incl. Windows) | Pure-Go **RFC 5424** (default, with `STRUCTURED-DATA` `[gosvn@32473 user="..." repo="..." auth="..." code="..."]`) and **RFC 3164** (legacy BSD) client supporting `unix:///dev/log`, `unix:///var/run/syslog`, `udp://host:514`, `tcp://host:514` (RFC 6587 octet-counting or LF framing), and `tls://host:6514` (RFC 5425 with optional CA and mTLS client cert). Configurable `--log-syslog-facility` (`daemon`, `auth`, `authpriv`, `local0`–`local7`) and `--log-syslog-format` (`rfc5424`\|`rfc3164`). |

**Non-blocking delivery and log hygiene**:

* Network syslog (`udp`/`tcp`/`tls`) writes through a bounded asynchronous ring
  buffer with reconnect backoff and a dropped-record counter so an unreachable
  or stalled SIEM collector never blocks Subversion reads or commits.
* `internal/serverlog` emits structured security/audit events (`auth_success`,
  `auth_failure`, `authz_denied`, `crl_revoked`, `config_reload`, `pki_renewed`)
  while stripping control characters/newlines to prevent log injection and
  never recording secrets, tokens, passphrases, or raw client arguments.

### 6.11 `server/webui` — read-only HTML5 repository browser (proposed P7, `!gosvn_no_webui`)

Browser vendors are deprecating and removing client-side XSLT 1.0
(`<?xml-stylesheet type="text/xsl"?>`), which renders Apache's `SVNIndexXSLT`
non-functional in modern browsers. `server/webui` replaces XSLT with a clean,
modern, visually appealing **server-rendered HTML5** repository browser built
entirely on Go's standard library (`html/template` + `embed.FS`, zero external
CDN assets, zero npm/JS build chain, `CGO_ENABLED=0`, works in air-gapped
networks).

* **Zero interference with Subversion DAV clients**:
  * Subversion clients (`svn`, `gosvn`, TortoiseSVN) never use directory `GET`
    for browsing (they use `PROPFIND`/`REPORT`).
  * Raw file `GET /svn/repo/trunk/file.go` (without `?view=...`) **always**
    returns unmodified raw file bytes, `ETag`, and `Content-Type` so skelta
    `GET`, `curl`, and direct downloads stay 100% compatible.
  * When `--web-ui` (or per-location `"WebUI": true`) is enabled and a browser
    issues `GET` on a parent path or repository directory with `Accept`
    preferring `text/html`, `server/dav` delegates to `server/webui`. Explicit
    `Accept: application/xml` (or legacy `IndexXSLT`) still serves XML;
    `IndexXSLT` is marked deprecated and emits a `--check-config` warning.
* **Views & layout** (query-driven so no repository path can ever collide;
  static embedded CSS/SVG assets served under `/!ui/assets/...` alongside
  `/!svn/`):
  * **Repository & directory browser (default directory `GET`, `?p=<rev>`)**:
    responsive two-pane layout with clickable path breadcrumbs, revision/peg
    selector (`HEAD` or `rN`), sorted directory/file table (icon, name, size,
    last-changed revision, author, relative/UTC date), and a **recent commits
    / activity side pane** scoped to the current path (showing latest N
    revisions, author, date, and summary).
  * **Commit log (`?view=log&r=<rev>&limit=50`)**: paginated commit history for
    the current path with changed-path action badges (`A`/`M`/`D`/`R`),
    copy-from links, and merged-revision indicators.
  * **Commit & range diff viewer (`?view=commit&r=<rev>` and
    `?view=diff&r1=<rev>&r2=<rev>`)**: commit metadata + changed-paths summary
    + unified and side-by-side HTML diffs generated server-side via
    `internal/diff` + `ralocal.Session`, with binary-file detection, property
    diffs, and per-file collapse/anchor links.
  * **File & blame viewer (`?view=file&p=<rev>`, `?view=blame&p=<rev>`)**:
    line-numbered text viewer (with linkable line anchors `#L42`), `svn:` and
    custom property table, raw download link, and revision/author-annotated
    blame view.
  * **Parent repository index** (`ListParentPath`): clean card/table index of
    authz-visible repositories showing youngest revision and last-commit date.
* **Modern visual design & customization**:
  * Responsive CSS Grid/Flexbox layout with automatic `prefers-color-scheme`
    light/dark themes, crisp monospace code/diff typography, and accessible
    contrast — functional with **zero JavaScript** (HTML `<details>`/`<summary>`
    for collapsible diffs and forms for revision/diff selection).
  * Operators can customize branding without XSLT via `--webui-css <file|url>`
    (appended stylesheet) or `--webui-template-dir <dir>` (override any
    `html/template` partial, validated by `--check-config` and hot-reloaded on
    `SIGHUP`).
* **Authz, security & DoS bounds**:
  * Every view runs through the request's already-authenticated, authz-bound
    `*ralocal.Session` (`SetUser`/`SetAuthz`) — unreadable directories, files,
    changed paths, and log metadata are filtered/redacted identically to `svn`,
    including AD and Entra ID group `authz` rules.
  * Strictly read-only (`GET`/`HEAD` only); no state-changing forms (no CSRF
    surface).
  * `html/template` contextual auto-escaping + strict
    `Content-Security-Policy: default-src 'none'; style-src 'self'; img-src 'self' data:; form-action 'self'`
    and `X-Content-Type-Options: nosniff` on all Web UI pages.
  * Configurable caps (`MaxWebUIFileBytes` default `2 MiB`,
    `MaxWebUIDiffBytes` default `4 MiB`, `MaxWebUILogEntries` default `100`)
    prevent large binaries or massive commits from exhausting server memory;
    oversized files/diffs display a clean truncation notice with a raw-download
    link.

---

## 7. Configuration

### 7.1 `svnserve.conf` (implemented; `[sasl]` GSSAPI proposed in P6)

`[general] anon-access`, `auth-access`, `password-db`, `authz-db` (disk path,
`^/` in-repo path, or `file://` URL), `groups-db`, `realm`,
`force-username-case`, `hooks-env`. Currently `[sasl] use-sasl = true` returns
`ErrBadConfigValue` until P6 lands `[sasl] use-sasl`, `min-encryption`,
`max-encryption`, `keytab`, and `service-principals`
([design-auth.md](./design-auth.md) §7.4, §11.2). `--config-file` overrides
per-repository files for parent-path deployments.

### 7.2 `gosvn-httpd` flags and `--locations` JSON (implemented + P6 extensions)

Single-mount deployments use CLI flags directly (`--listen`, `--parent-path` or
`--root-path`, `--mount-path`, repeatable `--location /prefix=parent:DIR`,
`--authz-file`, `--password-file`, `--require-user`, `--tls-cert`, `--tls-key`,
`--max-request-size`, `--max-concurrent-requests`, `--read-timeout`,
`--write-timeout`, and shared `-M`/`--cache-*` flags).

Multi-location deployments with independent policies and redirects use
`--locations locations.json` (documented in
[cmd/gosvn-httpd/README.md](../cmd/gosvn-httpd/README.md)):

```json
{
  "Locations": [
    {"Prefix": "/public", "Parent": "/srv/svn", "Mode": "mixed", "ListParentPath": true},
    {"Prefix": "/private", "Parent": "/srv/svn", "Mode": "user", "AuthzFile": "^/authz", "DenyRecursiveRoot": true}
  ],
  "Redirects": [
    {"From": "/old/", "To": "/public/", "Status": 301}
  ]
}
```

Supported `Mode` values: `anonymous`, `user`, `anonymous-off`, `mixed`
(`Satisfy Any`), `no-auth-when-anonymous`, `group`, `any`, `all`, and `plain`.
Proposed P6 top-level `AD` (keytab, SPNs, mTLS KB5014754 mapping, AD CS PKI
auto-enrollment, CRL policy) and `OIDC` (Microsoft Entra ID) blocks are
specified in [design-auth.md](./design-auth.md) §11.3.

### 7.3 Graceful configuration reload (both servers)

Both `gosvnserve` and `gosvn-httpd` support zero-downtime, fail-safe
configuration reload without dropping active connections, WebDAV transactions,
or `ra_svn` update/commit streams:

* **Triggers**:
  * **Explicit signal / service control**: `SIGHUP` on Linux/macOS (`systemd`
    `ExecReload=/bin/kill -HUP $MAINPID` with `sd_notify("RELOADING=1")` →
    `READY=1`, `launchd` `kill -HUP`) and `svc.ParamChange` on Windows SCM
    (`sc control <service> paramchange`).
  * **Automatic per-file detection**: `server.configPool` continues to
    transparently pick up `svnserve.conf`, `authz`, `groups-db`, `passwd`, and
    `htpasswd` updates via `(mtime, sha256)` stamp checks.
* **Atomic build–validate–swap protocol**:
  1. Load and construct a complete candidate runtime snapshot from disk
     (HTTP `locations.json` mux & redirects, `svnserve.conf`, `authz` +
     `groups-db`, `passwd`/`htpasswd`, TLS server cert/key, client CA/CRL
     bundles, SSH host keys / `authorized_keys` / `TrustedUserCAKeys` / KRL,
     Kerberos keytab + SPN list, AD/OIDC/`opkssh` configs).
  2. Validate the entire candidate snapshot before touching live traffic.
  3. **Fail-safe on error**: if any file is unreadable, syntactically invalid,
     or fails permission/load checks, log structured `ERROR` diagnostics
     (file, section/line, reason), **retain the previous active snapshot
     unchanged**, and restore `READY=1` without interrupting traffic.
  4. **Atomic swap on success**: replace an `atomic.Pointer[runtimeSnapshot]`
     so new connections and requests immediately use the new configuration
     (`tls.Config.GetCertificate` / `GetConfigForClient` for TLS, handler mux
     for HTTP, `Server` config snapshot for `svnproto` / `sshd`). In-flight
     sessions complete on the previous snapshot; retired keytab/key material is
     zeroed once reference counts drain.
* **Reloadable vs restart-required settings**:
  * *Reloadable in-place*: `locations.json` mounts/modes/redirects,
    `svnserve.conf`, `authz`, `groups-db`, `passwd`/`htpasswd`, TLS cert/key,
    client CA & CRLs, SSH host keys/`authorized_keys`/CA/KRL, Kerberos keytabs
    & SPN allowlists, AD group-specifier cache, OIDC/`opkssh` configs.
  * *Restart-required* (detected and logged as a warning if changed): listen
    addresses/ports (`--listen`, `--listen-port`, `--listen-ssh`), process-wide
    FSFS cache budget (`-M`), and OS service/user identity.

### 7.4 Configuration syntax check and live loadability verification

Both `gosvnserve` and `gosvn-httpd` provide two non-mutating validation flags
(supporting `--json` for machine-readable CI/deployment output and `--strict`
to treat warnings as errors) so operators can test a candidate configuration
before starting or reloading a live daemon:

```sh
# Fast offline syntax & schema check (zero network I/O)
gosvn-httpd --check-config --locations /etc/gosvn/locations.json
gosvnserve  --check-config --config-file /etc/gosvn/svnserve.conf -r /srv/svn

# Full preflight verification (syntax + repo open + authz + backend reachability)
gosvn-httpd --verify-config --verify-timeout 15s --locations /etc/gosvn/locations.json && systemctl reload gosvn-httpd
gosvnserve  --verify-config --verify-timeout 15s --config-file /etc/gosvn/svnserve.conf -r /srv/svn && systemctl reload gosvnserve
```

| Check category | `--check-config` (Tier 1: offline syntax & local files) | `--verify-config` (Tier 2: live loadability preflight) |
|----------------|---------------------------------------------------------|--------------------------------------------------------|
| **CLI, JSON & INI syntax** | Validates flags, `locations.json` (`DisallowUnknownFields`, mount prefixes, redirect rules), `svnserve.conf`, `hooks-env`, AD/OIDC/`opkssh` JSON, and verifies no config references a feature compiled out via `gosvn_no_*` | Same as Tier 1 |
| **Authz & user databases** | Parses disk `authz`, `groups-db` (detecting group cycles, invalid globs, unknown local `@group`s, invalid `ad:`/`entra:` prefix grammar), `passwd`, and `htpasswd` | Also resolves and parses in-repository `^/` and `file://` `authz` / `groups-db` files at HEAD inside each repository |
| **Repositories & storage** | Checks configured root / parent / repo paths exist and are directories | Opens every configured single repository and every repository under `ParentPath` / `-r` via `repos.OpenWithOptions`: verifies `format`, `db/fs-type == fsfs`, FSFS format compatibility (warns/fails if format ≤5 without `--read-only`), `YoungestRevision`, `UUID`, and write-lock directory permissions when writes are enabled |
| **Hooks** | Checks `hooks-env` INI syntax | Verifies configured hook scripts exist and have execute permission (without running any hook) |
| **TLS, SSH & keytab material** | Parses TLS cert/key pair match, checks expiry warning threshold, parses SSH host keys / `authorized_keys` / `TrustedUserCAKeys` / KRL, parses Kerberos keytab, enforces Unix `0600` permissions on private keys/keytabs | Verifies keytab contains non-weak enctype keys matching every configured SPN (`HTTP/<fqdn>`, `svn/<fqdn>`, `host/<fqdn>`) and verifies client CA / CRL bundle validity |
| **AD, PKI, OIDC & `opkssh`** *(when configured & compiled in)* | Schema & URL/SID/tenant format validation | Bounded by `--verify-timeout`: tests AD DNS SRV discovery (`ad/addns`), outbound Kerberos lease (`ad/kerberos`), LDAPS/GSSAPI session (`ad/adclient`), resolves every `ad:...` group in `authz` via `CanonicalizeSpec`, checks CRL freshness/reachability & AD CS CA discovery (without enrolling), and fetches OIDC discovery + JWKS documents |
| **Listeners** *(optional `--check-bind`)* | Validates listen host/port syntax | Optionally probes listener bindability when not already held by a running daemon |

Exit status is `0` when all checks pass (`1` on any error, or on warnings with
`--strict`). Human output prints a grouped `OK` / `WARN` / `FAIL` summary with
exact file paths and line numbers; `--json` emits a structured array of
`{category, target, status, message}` records.

---

## 8. Test strategy

1. **Conformance by construction.** `ra/conformance.Run` and `RunWrites`
   execute against `svn://` and `http://` sessions opened on an in-process
   go-svn server backed by a temp FSFS repository — the same suite that gates
   `ralocal`, `inmem`, and the clients against reference servers. Any
   divergence between our client and our server surfaces immediately.
2. **Reference client acceptance** (`-tags integration`): `svn` 1.14/1.15,
   `svnsync`, `svnrdump`, and `svnadmin verify` against `gosvnserve` and
   `gosvn-httpd`: checkout/update/switch/status/diff/log/blame/lock/unlock/
   commit (adds, copies, moves, props, large binaries, svndiff2), `svnsync
   init/sync` into and out of go-svn, `svnrdump dump|load`, authz-filtered
   checkouts, `--depth` variants, skelta mode (`allow-bulk-updates = off`).
3. **Cross-server repository sharing.** Commits alternate between `svnserve`
   and `gosvnserve` on the same repository directory; `svnadmin verify` and
   `admin.Verify` both pass; lock files interoperate.
4. **Transcript replay inverted.** The recorded ra_svn/DAV transcripts in
   `testdata/transcripts` are fed as client input to the server; responses are
   compared structurally (not byte-exact where timestamps/UUIDs differ).
5. **Authz table tests** ported from the reference `authz_tests.py`/
   `authz-test.c` cases (inheritance, globs, negation, `$authenticated`,
   group cycles → error).
6. **Fuzzing**: `FuzzSVNCommand` (arbitrary `Item` trees into the dispatcher),
   `FuzzAuthzParse`, `FuzzDAVRequest` (method/path/body triples), `FuzzIfHeader`.
7. **Admin**: `admin.Verify` on every `testdata/fsfs` fixture equals
   `svnadmin verify` outcome; `Pack` output is byte-identical to `svnadmin pack`
   for formats 6–8 (fixtures already generated packed); `Hotcopy` result passes
   both verifiers; `Upgrade(6→8)` result is accepted by `svnadmin`.
8. **Robustness**: slowloris/idle connections, oversized REPORT bodies,
   client disconnect mid-update (txn/lock cleanup), hook timeouts, disk-full
   during commit (proto-rev cleanup), concurrent commits (write-lock fairness),
   race detector on the accept loop and txn GC.
9. **Native SSHD, OS service & build-tag matrix**:
   * `server/sshd`: in-process `golang.org/x/crypto/ssh` client tests verifying
     `exec "svnserve -t"` conformance, rejection of shell/PTY/port-forwarding/
     `--tunnel-user` injection, `authorized_keys`/User CA/`opkssh`/`gssapi-with-mic`
     auth, and reference `svn+ssh://` integration.
   * `internal/osservice`: mock `$NOTIFY_SOCKET` `unixgram` server verifying
     `READY=1`/`WATCHDOG=1`/`RELOADING=1`/`STOPPING=1` and `LISTEN_FDS`
     activation on Linux; Windows SCM state-transition unit tests for both
     `gosvnserve` and `gosvn-httpd`.
   * **Graceful reload & config preflight**: unit tests exercising atomic
     `SIGHUP` reload (valid reload swaps snapshot without dropping an active
     update/commit; invalid reload preserves previous snapshot and logs error),
     `--check-config` syntax/permission rejection, and `--verify-config`
     against healthy, unreadable, corrupt-FSFS, broken-`^/authz`, and
     `ad/adtest` mock-AD repositories (including `--json` output and `--strict`).
   * **Native logging & direct syslog**: unit tests for `internal/serverlog`
     covering `SIGHUP` file reopen, mock `unixgram` `/run/systemd/journal/socket`
     field encoding, RFC 5424/3164 framing over local `unix`, `udp`, `tcp`, and
     `tls` listeners, bounded-queue drop behaviour on stalled collectors, and
     newline/control-char log-injection sanitization.
   * **Read-only Web UI (`server/webui`)**: `httptest` tests verifying that
     browser `GET` renders directory + commits pane, `?view=log`/`commit`/`diff`/
     `file`/`blame` enforce `server/authz` filtering and log redaction, raw
     file `GET` bytes/headers remain untouched for `svn` clients, CSP headers
     and `html/template` escaping block XSS payloads in filenames/commit logs,
     and oversized files/diffs truncate cleanly.
   * **Build-tag CI matrix**: `CGO_ENABLED=0 go build` + `go test` across key
     tag combinations (`gosvn_no_sshd`, `gosvn_no_ad`, `gosvn_no_pki`,
     `gosvn_no_krb5`, `gosvn_no_oidc`, `gosvn_no_opkssh`, `gosvn_no_osservice`,
     `gosvn_no_syslog`, `gosvn_no_webui`, and minimal all-disabled) to prevent
     accidental unconditional imports.

CI: `pure-go` matrix runs unit/conformance tests on all three OSes;
`integration` job gains the reference-client acceptance suite; a nightly job
runs the fuzzers.

---

## 9. Dependencies

| Module | Status | Used by | Why stdlib is insufficient | Isolation |
|--------|--------|---------|----------------------------|-----------|
| `golang.org/x/crypto/bcrypt` | Implemented | `server/userdb` | bcrypt `htpasswd` entries (`$2a$`, `$2b$`, `$2y$`) | `server/userdb` only (`golang.org/x/crypto` already in `go.mod`) |
| `golang.org/x/crypto/ssh` | Proposed (P6/P7) | `server/sshd` | Pure-Go SSHv2 server for self-terminated `svn+ssh://` | Gated by `!gosvn_no_sshd` (`golang.org/x/crypto` already in `go.mod`) |
| `golang.org/x/sys/windows/svc` | Implemented (`gosvnserve`), Proposed (`gosvn-httpd`) | `internal/osservice` | Native Windows Service Control Manager + Event Log without cgo | `windows && !gosvn_no_osservice` (`golang.org/x/sys` already in `go.mod`) |
| `github.com/otuschhoff/gokrb5/v9` | Proposed (P6) | `auth/kerberos`, `server/ad` | Pure-Go Kerberos 5, SPNEGO, SASL GSSAPI (RFC 4752), PAC decoding | Behind `server.GSSAcceptor`, gated by `!gosvn_no_krb5` ([design-auth.md](./design-auth.md) §13) |
| `github.com/otuschhoff/adbind/ad` | Proposed (P6) | `server/ad` | Active Directory topology discovery, LDAPS/GSSAPI pool, `tokenGroups` / `1.2.840.113556.1.4.1941`, `adtls` | Optional `server/ad` adapter, gated by `!gosvn_no_ad` ([design-auth.md](./design-auth.md) §13) |
| `github.com/otuschhoff/adbind/pki` | Proposed (P6) | `server/ad/pki` | AD CS `MS-WCCE`/`MS-ICPR`/`MS-XCEP` TLS enrollment & RPC CRLs | Optional `server/ad/pki` adapter, gated by `!gosvn_no_pki` ([design-auth.md](./design-auth.md) §13) |
| `github.com/openpubkey/openpubkey` | Proposed (P6) | `server/opkssh` | OpenPubkey PK Token verification for keyless OIDC SSH (`svn+ssh://`) | Optional `server/opkssh` adapter, gated by `!gosvn_no_opkssh` ([design-auth.md](./design-auth.md) §13) |

Everything else (TCP/HTTP/1.1/HTTP/2 listeners, TLS, XML, zlib/LZ4, INI/JSON,
OIDC JWKS verification) uses the Go standard library and in-tree packages.

---

## 10. Security considerations

* **Fail closed on authz**: unreadable/unparsable authz → deny all; missing
  `authz-db` with `anon-access = none` → auth required; never fall back to open.
* **Path canonicalisation** before any authz check (`svn/path` canonicalisers,
  reject `..`, control characters, non-UTF-8, `.svn` names not special).
* **Hooks** use the hook-specific `hooks-env` section or, failing that,
  `[default]`. A configured environment replaces the server environment.
  With neither section populated, hooks inherit the server environment on
  Windows and start with an empty environment on Unix. Hooks run with a timeout
  (`hook-timeout`, default unlimited to match reference, recommended set) and
  with stdin closed unless the hook consumes it; stderr is relayed to the client
  as the reference does.
* **Resource bounds**: `Item` decoder limits already present; DAV bodies capped
  (`max-request-body`), REPORT fan-out limited (`max-log-entries`,
  `max-update-paths` — `mod_dontdothat` equivalents), per-connection idle and
  header timeouts, txn GC, listener backlog.
* **Credential handling**: Digest nonces are HMAC-signed with a per-process key
  and expire; CRAM-MD5 challenges are single-use; passwords are compared in
  constant time; nothing secret is logged.
* **TLS**: min 1.2, HTTP/2 via `net/http`, OCSP stapling not in scope, ALPN default.
* **Native SSHD hardening (`server/sshd`)**: rejects all non-`session` channels,
  forwarding, PTY, shell, and SFTP requests; rejects any `exec` command other
  than `svnserve -t` (never honouring client-passed `--tunnel-user` or `-r`);
  enforces `HandshakeTimeout`, `MaxAuthAttempts`, and `0600` host-key file
  permissions; disables weak SSH ciphers/KEX/MACs.
* **Multi-tenancy**: parent-path deployments never leak repository existence
  across authz boundaries (404 vs 403 policy matches `mod_dav_svn`: 403 for
  known-but-forbidden roots only when `list-parent-path` is on).

### 10.1 Runtime hardening, streaming, and protocol special cases

The `server/` packages enforce several non-obvious invariants to preserve both
Apache wire parity and DoS/panic resilience under concurrent load:

* **Streaming DAV `REPORT`, `PROPFIND`, & `GET` responses (`server/dav`):**
  `REPORT` handlers (`update-report`, `replay-report`, `log-report`,
  `get-locations`, `get-location-segments`, `mergeinfo-report`,
  `file-revs-report`, `list-report`) stream XML output through a pooled 32 KiB
  `bufio.Writer` (`acquireReportWriter`) after pre-validating arguments and
  repository state so invalid requests still return clean `4xx`/`5xx` responses
  before `200 OK` is committed. File `GET` streams fulltexts (`io.Copy`) and
  svndiff deltas (`delta.SendStream`) directly from FSFS; non-empty `PROPFIND
  Depth:1` collections and large directory `GET` listings (`> 64` entries)
  likewise stream through pooled 32 KiB writers in `O(1)` buffer memory
  (resolving the final `Depth:1` child lock headers before `WriteHeader`), while
  `PROPFIND Depth:0`, empty `Depth:1` collections, and small directory `GET`
  responses (`<= 64` entries) remain buffered with an exact `Content-Length`.
  `PROPFIND`/directory loops and history `REPORT` callbacks check `ctx.Err()`
  per entry, and `responseTracker` tracks response commitment so mid-stream
  failures abort cleanly rather than appending trailing `<D:error>` XML to an
  already-started HTTP body.
* **Bounded DAV request bodies & activity sweeps (`server/dav`):** `Handler`
  applies `http.MaxBytesReader` whenever `MaxRequestSize > 0`, while control XML
  decoders (`REPORT`, `LOCK`, `MERGE`, `CHECKOUT`) and skel `POST`
  (`create-txn`) additionally enforce a 16 MiB default ceiling
  (`maxDAVXMLRequestBytes`), mapping `*http.MaxBytesError` to
  `413 Request Entity Too Large`. `PROPFIND` and `PROPPATCH` XML bodies are
  bounded to 1,000,000 bytes (`LimitXMLRequestBody`), and stale
  `dav/activities.d/` cleanup uses a process-wide throttled sweep with bounded
  transaction-abort timeouts (`activityAbortTimeout`).
* **`svn://` nil/typed-nil, error-chain, and request-budget guards
  (`server/svnproto`):** `Serve` and `ServeConn` reject nil receivers (closing
  owned listeners/`io.Closer` streams before returning `errNilServer`), reject
  typed-nil interfaces (e.g. `(*net.TCPConn)(nil)`) before wrapping or calling
  `RemoteAddr`, and reject negative `MaxConnections` (`chan struct{}` has
  zero-byte elements, so positive `MaxConnections` allocates no ring buffer).
  Wire failure serialization uses `boundedSVNError` (left-first DFS capped at
  `maxErrorChainDepth = 64` visits and child pushes) so cyclic or wide
  multi-error chains cannot spin or exhaust memory while preserving primary
  `*svn.Error` precedence over bare `svn.Code`. Command decoding scales
  `DecodeLimited` item/byte budgets with `Server.MaxRequestSize` (defaulting to
  256 KiB items / 64 MiB string bytes so 20k-target `lock-many` commands fit).

---

## 11. Design decisions

1. **Binary packaging (resolved — dedicated binaries).** Standalone binaries
   `cmd/gosvnserve`, `cmd/gosvn-httpd`, and `cmd/gosvnsync` ship as thin CLI
   wrappers around `server/svnproto`, `server/dav`, and `svnsync` (with
   `cmd/gosvnadmin` planned for P0), matching Apache Subversion's operational
   layout.
2. **HTTPv1 read surface (resolved — full read surface implemented).**
   `server/dav` serves `vcc`, `bln`, and `bc` discovery and read endpoints
   alongside HTTPv2 (`--disable-v2` exercises HTTPv1-only mode in tests).
3. **Caching layer (resolved — implemented).** `fsfs.Cache` (configured via
   `internal/cacheflags`: `-M/--memory-cache-size`, `--cache-txdeltas`,
   `--cache-fulltexts`, `--cache-nodeprops`, `--cache-revprops`, `--block-read`)
   is shared across repositories in both `gosvnserve` and `gosvn-httpd`.
4. **HTTP multi-location configuration (resolved — JSON `--locations`).**
   `gosvn-httpd` uses strict JSON (`DisallowUnknownFields`) for multi-location
   mounts, access modes, and prefix redirects rather than inventing a custom
   Apache-like DSL.
5. **Format upgrades for ≤5 (proposed for P0).** `gosvnadmin upgrade` upgrades
   formats 6/7 → 8 in place and refuses ≤5 with `dump`/`load` instructions,
   matching upstream guidance.
6. **Write access for read-only formats (resolved).** Formats 1–5 are served
   read-only; write attempts fail with `ErrFSUnsupportedFormat`.

---

## 12. Phased implementation status

| Phase | Status | Deliverables | Notes / Acceptance |
|-------|--------|--------------|--------------------|
| **P0 Admin tooling** | **Proposed** | `admin` package (`Verify` full tree/checksums/rep-cache, `Pack`, `Hotcopy`, `ListTxns/RemoveTxns`, `ListLocks/RemoveLocks`, `SetRevProp/SetLog`, `SetUUID`, `Upgrade 6/7→8`, `Recover`, `Info`); `cmd/gosvnadmin` | `repos.Create/Dump/Load` and `fsfs.FS.Verify` (L2P/P2L indexes) already exist; full `svnadmin` CLI parity remains |
| **P1 Server core** | **Implemented** | `server` (`Locator`, `RepoConfig`, `LoadAuthzFile`, `configPool`), `server/authz` (Subversion 1.15.0 port), `server/userdb` (`passwd` + `htpasswd` bcrypt/`$apr1$`/`{SHA}`), `ralocal.Session.SetAuthz` | Golden & differential `authz` tests, `^/` in-repo rules, SHA-256 config cache |
| **P2 `svn://` read-only** | **Implemented** | `server/svnproto` accept loop, greeting, `ANONYMOUS`/`CRAM-MD5`/`EXTERNAL`, all read & history commands, reporter + wire editor, `replay(-range)`, `list`, `-d/-i/-t/-X/-r/-R`, `cmd/gosvnserve` | Conformance & reference `svn` integration tests passing |
| **P3 `svn://` write** | **Implemented** | `commit` ingestion, `change-rev-prop(2)`, `lock`/`lock-many`/`unlock`/`unlock-many`, `mustHaveAccess` step-up auth, hook stderr relay | Conformance write & hook integration suites passing |
| **P4 HTTP read-only** | **Implemented** | `server/dav` `!svn/` router, `OPTIONS`, `PROPFIND`, `GET`/`HEAD`, bulk & skelta `update-report`, all read `REPORT`s, `AccessPolicy`, TLS/HTTP2, `cmd/gosvn-httpd` + `--locations` | Conformance, HTTPv1/v2, and `mod_dontdothat` (`DenyRecursiveRoot`) tests passing |
| **P5 HTTP write** | **Implemented** | `POST !svn/me` (`create-txn`, `create-txn-with-props`), `PUT`/`MKCOL`/`DELETE`/`COPY`/`MOVE`/`PROPPATCH` on `txr`/`vtxr`, `MERGE`, revprop `PROPPATCH`, `LOCK`/`UNLOCK`, `If:` parsing | Reference `svn` commit/lock/revprop & `gosvnsync` interop passing |
| **P6 Enterprise authn & authz** | **Proposed** | `gokrb5/v9` `Negotiate` & SASL `GSSAPI` acceptors, multi-SPN keytab, `adbind/ad` backend + AD/Entra group `authz`, `adbind/pki` TLS auto-enrollment + CRL + KB5014754 mTLS mapping, Entra ID HTTP `Bearer`/JWT bridge, `server/sshd` native SSHD mode + `opkssh` verifier, `gosvn_no_*` build tags | Full specification and sub-phases A1–A7 in [design-auth.md](./design-auth.md) |
| **P7 Operations, native services & replication** | **Partially implemented** | Implemented: `fsfs.Cache` + `internal/cacheflags`, `gosvnserve` Windows SCM `--service`, request/concurrency/timeout guards, `ListParentPath`, `svnsync` + `cmd/gosvnsync`. Remaining: shared `internal/osservice` (`systemd` `sd_notify`/watchdog/`LISTEN_FDS`, `gosvn-httpd` Windows SCM `--service` + Event Log, macOS `launchd` templates), `internal/serverlog` (native `journald`/Event Log/`launchd` + direct RFC 5424/3164 syslog), `server/webui` (read-only HTML5 repo browser with commits/log pane, diff & file/blame viewer replacing XSLT), atomic graceful reload (`SIGHUP`/`ParamChange`), `--check-config` & `--verify-config` preflight validators, `gosvn_no_*` CI build-tag matrix, optional `server/ops` metrics hook & abandoned DAV txn TTL sweep | See §6.8–§6.11, §7.3–§7.4, [cmd/gosvnserve/README.md](../cmd/gosvnserve/README.md), and [cmd/gosvn-httpd/README.md](../cmd/gosvn-httpd/README.md) |
