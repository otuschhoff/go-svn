# go-svn

[![CI](https://github.com/otuschhoff/go-svn/actions/workflows/ci.yml/badge.svg)](https://github.com/otuschhoff/go-svn/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/otuschhoff/go-svn?include_prereleases&sort=semver)](https://github.com/otuschhoff/go-svn/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/otuschhoff/go-svn.svg)](https://pkg.go.dev/github.com/otuschhoff/go-svn)
[![Go Version](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

`go-svn` is a pure-Go (`CGO_ENABLED=0`) Subversion implementation for embedding
repository access, working-copy operations, FSFS storage, and repository
servers in Go programs. It is wire- and on-disk-compatible with Apache
Subversion and ships standalone CLI and server binaries.

> **Status:** Pre-1.0. Test compatibility against your repositories and
> workflows before replacing the native Subversion client or servers in
> production.

## Architecture

![go-svn Component Architecture](docs/architecture.svg)

## Binaries & Install

Go 1.26 or newer is required. All binaries and libraries build without cgo
(`CGO_ENABLED=0`).

| Binary | Role | Documentation |
| --- | --- | --- |
| `gosvn` | Subversion-compatible CLI client (`checkout`, `update`, `commit`, `merge`, `diff`, `log`, `blame`, `status`, `patch`, `auth`) | `gosvn help` |
| `gosvnadmin` | Repository administration CLI (`create`, `pack`, `verify`, `hotcopy`, `dump`, `load`, `lstxns`, `rmtxns`, `lslocks`, `rmlocks`, `setuuid`, `setrevprop`, `delrevprop`, `info`) | [cmd/gosvnadmin/README.md](cmd/gosvnadmin/README.md) |
| `gosvnsync` | Repository mirroring CLI (`init`, `sync`, `copy-revprops`) | [cmd/gosvnsync](cmd/gosvnsync) |
| `gosvnserve` | `svn://` and `svn+ssh://` server daemon (TCP, inetd/tunnel, Windows SCM) | [cmd/gosvnserve/README.md](cmd/gosvnserve/README.md) |
| `gosvn-httpd` | HTTP/HTTPS WebDAV/DeltaV HTTPv2 server with multi-location mounts | [cmd/gosvn-httpd/README.md](cmd/gosvn-httpd/README.md) |

```sh
# Install the CLI client
go install github.com/otuschhoff/go-svn/cmd/gosvn@latest

# Build any binary from source without cgo
CGO_ENABLED=0 go build ./cmd/gosvn
CGO_ENABLED=0 go build ./cmd/gosvnadmin
CGO_ENABLED=0 go build ./cmd/gosvnsync
CGO_ENABLED=0 go build ./cmd/gosvnserve
CGO_ENABLED=0 go build ./cmd/gosvn-httpd
```

## Command line

```sh
gosvn checkout https://svn.example.com/repos/project/trunk project
gosvn status project
gosvn update project
gosvn commit -m "Describe the change" project
gosvn log --xml https://svn.example.com/repos/project/trunk
```

Run `gosvn help` or `gosvn help COMMAND` for the supported command surface.

### Authentication & encoding

- **Credential sources**: `--username`/`--password`, the Subversion auth cache, or a terminal prompt. In automation, combine `--non-interactive` with `--password-from-stdin` (reads one line; do not also read targets/files from stdin) to avoid exposing passwords in the process list.
- **Auth cache**: Pass `--no-auth-cache` to read existing credentials without persisting new ones (matching Apache `svn`). Inspect or prune cached entries with `gosvn auth` (passwords hidden unless `--show-passwords` is passed; preview `gosvn auth PATTERN ...` before `--remove`).
- **Plaintext & platform stores**: The default `store-plaintext-passwords = ask` does not persist passwords non-interactively; enabling plaintext storage writes unencrypted secrets (protect the config directory; Unix `0600` mode does not configure Windows ACLs). Platform keyrings (`[auth] password-stores` such as Keychain, GNOME Keyring, KWallet, Wincrypt) are not used.
- **Text encoding**: For log messages, lock comments, and textual `svn:` properties, `--encoding` supports UTF-8, ASCII, and ISO-8859-1 (Latin-1); custom properties retain their raw bytes and reject `--encoding`.

## Libraries

Use [`client`](client) for high-level Subversion workflows, [`ra`](ra) for
protocol-neutral repository sessions, [`wc`](wc) for WC-NG working copies,
[`repos`](repos) for repository transactions/hooks/dump-load, [`fs`](fs) /
[`fs/fsfs`](fs/fsfs) for direct FSFS storage, and [`server`](server) for
embedding `svn://` or WebDAV HTTPv2 servers.

```go
package main

import (
	"context"
	"log"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func main() {
	c := client.New(&ra.Callbacks{})
	rev, err := c.Checkout(
		context.Background(),
		"https://svn.example.com/repos/project/trunk",
		"project",
		svn.InvalidRevnum,
		wc.UpdateOptions{Depth: svn.DepthInfinity},
	)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("Checked out revision %d", rev)
}
```

> **Note for embedders:** Library sessions no longer load user configuration or
> register a disk auth provider automatically. Opt into CLI defaults explicitly
> with `cfg, err := config.Load("")` and
> `&ra.Callbacks{Config: cfg, Auth: auth.NewCommandLineBaton(cfg, false)}`.
> See [docs/embedding.md](docs/embedding.md) for details.

## Compatibility

| Surface | Support |
| --- | --- |
| Build | Pure Go with `CGO_ENABLED=0`; Linux, macOS, and Windows (including `windows/arm64`) |
| Repository access | `file://`, `svn://`, `svn+ssh://`, `http://`, `https://` (HTTPv2 commits; HTTPv1 shared reads) |
| Repository storage | FSFS formats 1–8 (read), formats 6–8 (write), packing, L2P/P2L indexes, optional `rep-cache.db` |
| Working copies | WC-NG format 31 read/write; format 32 read-only & upgrade support |
| Servers | `gosvnserve` (`svn://`, `svn+ssh://`, Windows SCM) and `gosvn-httpd` (WebDAV/DeltaV HTTPv2) |
| CLI | Core read, working-copy, repository mutation, merge, patch, lock, property, and sync commands |
| Output | Native-style text; XML for `info`, `log`, `list`, `status`, `blame`, diff summary, and `proplist` |

Subversion has a broad compatibility surface. Unsupported server capabilities,
repository formats, or command flags fail explicitly rather than silently
changing semantics.

## Documentation

- [Conformance & Deviations](docs/conformance.md) — Apache Subversion 1.14.x / 1.15.x compatibility matrix, deviations, and verification methodology
- [Conformance & Performance Results](docs/conformance-results.md) — tracked integration test runs and benchmark baselines
- [Embedding Guide](docs/embedding.md) — client lifecycle, credentials, concurrency, private local mirrors
- [RA Cookbook](docs/ra-cookbook.md) — lower-level `ra.Session` and `delta.Editor` examples
- [Performance](docs/perf.md) — benchmark methodology and baselines
- [Troubleshooting](docs/troubleshooting.md) — backend registration, auth, TLS, and WC recovery
- [gosvnserve Reference](cmd/gosvnserve/README.md) — daemon flags, limits, caching, and Windows SCM
- [gosvn-httpd Reference](cmd/gosvn-httpd/README.md) — multi-location JSON mounts, authz modes, and redirects
- [Design Specification](DESIGN.md) & [Server Design](docs/design-server.md) — architecture and protocol scope
- [Authentication Design](docs/design-auth.md) — Kerberos/GSSAPI/SSPI/PKINIT, Active Directory, mTLS/PKI, Entra ID, and OpenPubkey SSH
- [Changelog](CHANGELOG.md) — notable changes and migration notes

## Dependency policy

Runtime dependencies are kept small and pure Go. `modernc.org/sqlite` provides
WC-NG and optional `rep-cache.db` SQLite access without cgo (custom SQLite
drivers are supported via `-tags gosvn_no_modernc`); `golang.org/x/crypto`
powers built-in pure-Go `svn+ssh://` transport and server `htpasswd` bcrypt
verification (compile-time removable in `rasvn` via `-tags gosvn_no_ssh`);
`golang.org/x/term` and `golang.org/x/sys` support terminal credential prompts
and OS integration.
Protocol, delta, repository, server, and working-copy behavior is implemented
in this module. Dependencies are pinned in [go.mod](go.mod) and scanned with
`govulncheck` in CI.

## Development

```sh
make check              # gofmt check, CGO_ENABLED=0 build, go vet, and unit tests
make race               # CGO_ENABLED=1 go test -race ./...
make lint               # go vet, golangci-lint, staticcheck, and govulncheck
FUZZTIME=10s make fuzz  # Run all 14 fuzz targets locally
make benchmark          # Run deterministic package benchmarks
make integration        # Run integration tests (requires Apache svn / mod_dav_svn)
```

Nightly CI runs each decoder fuzz target for at least ten minutes.

For the trigger matrix, analysis jobs, and security checks, see [docs/ci-pipeline.md](docs/ci-pipeline.md).
For implemented and proposed compile-time feature tags, see [docs/build-tags.md](docs/build-tags.md).

## Contributing & Security

- Contributions are welcome — see [CONTRIBUTING.md](CONTRIBUTING.md) and our [Code of Conduct](CODE_OF_CONDUCT.md).
- To report a security vulnerability privately, see [SECURITY.md](SECURITY.md).

## Contributors & Acknowledgments

`go-svn` is built and maintained with major contributions from:

- [Oliver Tuschhoff](https://github.com/otuschhoff)
- [Clickin](https://github.com/Clickin)

See the full [GitHub contributors list](https://github.com/otuschhoff/go-svn/graphs/contributors).

`go-svn` is an independent pure-Go implementation guided by the Apache
Subversion protocol, format, and CLI specifications; it is not endorsed by The
Apache Software Foundation (see [NOTICE](NOTICE)).

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).