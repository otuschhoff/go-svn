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

- **Rooted metadata & externally-addressed lookups (`os.OpenRoot`)**: Externally-reachable and metadata read paths in `fs/fsfs` — including repository metadata readers (`format`, `uuid`, `current`, `txn-current`, pack manifests), lock-digest lookups (`locks.go`), and `OpenTxn` protorevision/transaction resumption & repository advisory locks (`withRepoLock`) — open relative paths via `os.OpenRoot` under `<repo>/db` (or `<repo>` for top-level `format`/`uuid`), rejecting symlinks inside `db/` while still permitting `<repo>` and `<repo>/db` themselves to be administrator-managed symlinks. (Internal write/staging helpers that operate after transaction creation within a trusted local repository directory still use path-joined `os.OpenFile`.)
- **Regular-file & bounded-size verification**: Repository metadata readers (`revfile.go`) and `OpenTxn` resumption open descriptors with `O_NONBLOCK` on Unix before checking `FileMode.IsRegular()` and strict byte caps; remaining configuration and transaction-property readers (`fsfsconf.go`, `txn.go`) likewise verify `FileMode.IsRegular()` and byte limits on the open handle so device nodes or oversized files cannot exhaust memory.

### Protocol-Mandated Cryptographic Primitives

Wire and on-disk compatibility with Apache Subversion requires several legacy cryptographic algorithms that static analyzers (such as CodeQL `go/weak-sensitive-data-hashing`) flag if used for modern password storage. Their scope and compensating controls in `go-svn` are:

| Surface | Algorithm | Why Required | Operator Guidance |
| --- | --- | --- | --- |
| FSFS representations, `rep-cache.db`, lock path digests, WC-NG pristines, wire checksums | `MD5`, `SHA-1` | Mandated by Apache Subversion FSFS/WC-NG formats and `ra_svn` / WebDAV integrity headers (`libsvn_fs_fs`, `libsvn_wc`). | Integrity/addressing digests only — never used for password hashing. |
| `svn://` SASL/auth (`internal/crammd5`) | `CRAM-MD5` (RFC 2195) | Native challenge-response mechanism implemented by stock `svnserve` and `svn` clients when SASL is not used. | Prefer **`svn+ssh://`** over `svn://` on untrusted networks. |
| HTTP Digest client authentication (`radav`) | `MD5`, `MD5-sess`, `SHA-256`, `SHA-256-sess` (RFC 7616) | Client interoperability with Apache `httpd` + `mod_auth_digest` (`gosvn-httpd` / `server/dav` uses HTTP Basic against `server/userdb`). | Connect over **`https://` (TLS)** and configure `SHA-256` on `mod_auth_digest` where supported. |
| Apache `htpasswd` verifiers (`server/userdb`) | `bcrypt` (`$2y$`/`$2a$`), `$apr1$` (APR1-MD5), `{SHA}` | Read-only compatibility with existing Apache `htpasswd` files migrated from `httpd`. | Always provision **`bcrypt` (`htpasswd -B`)** entries; plaintext `htpasswd` entries are rejected. |

### OpenSSF Scorecard & Code Scanning Posture

Weekly OpenSSF Scorecard scans ([`.github/workflows/scorecard.yml`](.github/workflows/scorecard.yml)) upload supply-chain findings to GitHub Code Scanning. Four recurring alerts reflect solo-maintainer governance settings, CodeQL's language-scoped PR trigger, or current pre-1.0 project stage rather than code defects:

- **`Branch-Protection` & `Code-Review` (`alerts #45, #47`)**: `main` is protected by the `Protect main` GitHub Repository Ruleset enforcing PR-only merges with zero bypass actors (including repository owners/admins), required CI status checks, and resolved review threads. Because GitHub disallows PR authors from self-approving their own pull requests in a solo-maintainer repository, human approver count, `CODEOWNERS` approval, stale-review dismissal, and last-push human approval are intentionally not required; automated GitHub Copilot reviews post as `COMMENTED` with mandatory thread resolution before merge.
- **`SAST` (`alert #46`)**: CodeQL runs via GitHub's managed Default Setup (`security-extended` query suite) on every PR and push that modifies analyzed code (Go, GitHub Actions, Python). Documentation-only PRs skip language analysis (`CodeQL` skipped), so Scorecard's rolling 30-commit window reports fewer than 30/30 commits with SAST check runs.
- **`CII-Best-Practices` (`alert #48`)**: `go-svn` is pre-1.0 and has not yet registered for an external OpenSSF Best Practices badge.

