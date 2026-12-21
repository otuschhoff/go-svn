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
- **Continuous fuzzing & scanning**: CI runs `govulncheck` on every push/PR and runs 14 decoder/parser fuzz targets nightly.
