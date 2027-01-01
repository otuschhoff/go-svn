# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `go-svn` (including its protocol parsers, credential/authentication handling, FSFS/WC-NG parsers, `gosvnserve`, or `gosvn-httpd`), please **do not** open a public GitHub issue.

Instead, report it privately using one of the following channels:

1. **GitHub Security Advisories** (preferred): Open a private vulnerability report at
   `https://github.com/otuschhoff/go-svn/security/advisories/new`.
2. **Email**: Contact the maintainer directly at `mail@oliver-tuschhoff.de`.

Please include:
- A description of the vulnerability and its potential impact.
- Affected package(s), binary, or protocol surface (`svn://`, `http(s)://`, `file://`, FSFS, WC-NG).
- Minimal reproduction steps or a proof-of-concept test case.

We aim to acknowledge reports within 72 hours and coordinate a fix and disclosure timeline with you.

## Security Posture & Supported Versions

`go-svn` is currently **pre-1.0**. Security fixes are applied to the `main` branch.

### Operational Notes

- **Plaintext credential storage**: `gosvn` defaults to `store-plaintext-passwords = ask` and does not persist plaintext credentials non-interactively. Enabling plaintext storage writes unencrypted secrets to the Subversion config directory; protect directory permissions accordingly.
- **Unencrypted protocols**: `svn://` is not encrypted; use `svn+ssh://` or TLS (`https://`) for untrusted networks.
- **Server binaries**: Review the security and limit flags in [`cmd/gosvnserve/README.md`](cmd/gosvnserve/README.md) and [`cmd/gosvn-httpd/README.md`](cmd/gosvn-httpd/README.md) before exposing servers beyond isolated environments.
- **Continuous fuzzing & scanning**: CI runs `govulncheck` and CodeQL (`security-extended`) on every push/PR and runs all 27 fuzz targets in [`scripts/fuzz-targets.txt`](scripts/fuzz-targets.txt) on schedule.

### Repository Filesystem Confinement

- **Rooted `<repo>/db` confinement (`os.OpenRoot`)**: Repository initialization (`Create` in `fs/fsfs/create.go`) and metadata cache-stamp statting (`readRepoMetaStamps` in `fs/fsfs/open.go`) operate under `os.OpenRoot(<repo>)`; UUID updates (`SetUUID` in `fs/fsfs/open.go`), transaction allocation, resumption, staging, and commit publication (`BeginTxn`, `OpenTxn`, `.txn/*`, `txn-protorevs/*`, `db/txn-current`, and `db/current` in `fs/fsfs/{txn,txnpersist,opentxn,txnroot,repwrite,commit}.go`), representation-cache SQLite VFS operations (`rep-cache.db` and its rollback/super-journals in `fs/fsfs/repcache_modernc.go`), revision-property reads/writes/splits (`fs/fsfs/revprops.go`), physical pack manifests (`fs/fsfs/revfile.go`), file locks (`fs/fsfs/locks.go`), `node-origins` caches (`fs/fsfs/tree.go`), and repository/transaction advisory locks (`withRepoLock` in `fs/fsfs/lockfile.go`) open, stage, rename, and remove relative paths strictly via `os.OpenRoot(<repo>/db)`, rejecting symlinks inside `db/` while still permitting `<repo>` and `<repo>/db` themselves to be administrator-managed symlinks. (Read-only revision/metadata helpers in `fs/fsfs/revfile.go` preserve administrator-provisioned symlinks to regular files and fall back to `os.OpenRoot` after `filepath.EvalSymlinks` when a resolved path contains `".."`.)
- **Regular-file & bounded-size verification**: Repository metadata, `db/fsfs.conf`, `db/txn-current`, `OpenTxn`, `protorev`, `rep-cache.db`, `revprops`, `locks`, and `node-origins` opens include `O_NONBLOCK` on Unix before checking `FileMode.IsRegular()` on the open descriptor so writerless FIFOs and device nodes fail cleanly without stalling in `open(2)`. Small metadata, `db/fsfs.conf`, `OpenTxn` metadata/indexes, `revprops`, `locks`, `node-origins`, and pack manifests additionally enforce strict read byte caps (while `protorev` and `rep-cache.db` are streamed / SQLite-managed).

### Protocol-Mandated Cryptographic Primitives

Wire and on-disk compatibility with Apache Subversion requires several legacy cryptographic algorithms that static analyzers (such as CodeQL `go/weak-sensitive-data-hashing`) flag if used for modern password storage. Their scope and compensating controls in `go-svn` are:

| Surface | Algorithm | Why Required | Operator Guidance |
| --- | --- | --- | --- |
| FSFS representations, `rep-cache.db`, lock path digests, WC-NG pristines, wire checksums | `MD5`, `SHA-1` | Mandated by Apache Subversion FSFS/WC-NG formats and `ra_svn` / WebDAV integrity headers (`libsvn_fs_fs`, `libsvn_wc`). | Integrity/addressing digests only — never used for password hashing. |
| `svn://` auth (`rasvn`, `server/svnproto`, `server/userdb`) | `CRAM-MD5` (RFC 2195) | Native challenge-response mechanism implemented by stock `svnserve` and `svn` clients when SASL is not used. | Prefer **`svn+ssh://`** over `svn://` on untrusted networks. |
| HTTP Digest client authentication (`radav`) | `MD5`, `MD5-sess`, `SHA-256`, `SHA-256-sess` (RFC 7616) | Client interoperability with Apache `httpd` + `mod_auth_digest` (`gosvn-httpd` / `server/dav` uses HTTP Basic against `server/userdb`). | Connect over **`https://` (TLS)** and configure `SHA-256` on `mod_auth_digest` where supported. |
| Apache `htpasswd` verifiers (`server/userdb`) | `bcrypt` (`$2y$`/`$2b$`/`$2a$`), `$apr1$` (APR1-MD5), `{SHA}` | Read-only compatibility with existing Apache `htpasswd` files migrated from `httpd`. | Always provision **`bcrypt` (`htpasswd -B`)** entries; plaintext `htpasswd` entries are rejected. |

### OpenSSF Scorecard & Code Scanning Posture

Weekly OpenSSF Scorecard scans ([`.github/workflows/scorecard.yml`](.github/workflows/scorecard.yml)) upload supply-chain findings to GitHub Code Scanning. Four recurring alerts reflect solo-maintainer governance settings, CodeQL's language-scoped PR trigger, or current pre-1.0 project stage rather than code defects:

- **`Branch-Protection` & `Code-Review` (`alerts #45, #47`)**: `main` is protected by the `Protect main` GitHub Repository Ruleset enforcing PR-only merges with zero bypass actors (including repository owners/admins), required CI status checks, and resolved review threads. Because GitHub disallows PR authors from self-approving their own pull requests in a solo-maintainer repository, human approver count, `CODEOWNERS` approval, stale-review dismissal, and last-push human approval are intentionally not required; automated GitHub Copilot reviews post as `COMMENTED` with mandatory thread resolution before merge.
- **`SAST` (`alert #46`)**: CodeQL runs via GitHub's managed Default Setup (`security-extended` query suite) on every PR and push that modifies analyzed code (Go, GitHub Actions, Python). Documentation-only PRs skip language analysis (`CodeQL` skipped), so Scorecard's rolling 30-commit window reports fewer than 30/30 commits with SAST check runs.
- **`CII-Best-Practices` (`alert #48`)**: `go-svn` is pre-1.0 and has not yet registered for an external OpenSSF Best Practices badge.
