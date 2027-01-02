# gosvnadmin

`gosvnadmin` is `go-svn`'s pure-Go (`CGO_ENABLED=0`) Subversion repository
administration CLI, compatible with Apache Subversion's `svnadmin` for FSFS
repositories.

## Build & Install

```sh
# Install from module
CGO_ENABLED=0 go install github.com/otuschhoff/go-svn/cmd/gosvnadmin@latest

# Build from source
CGO_ENABLED=0 go build ./cmd/gosvnadmin
```

## Supported Subcommands

| Subcommand | Usage | Description |
| --- | --- | --- |
| `create` | `gosvnadmin create REPOS_PATH [--fs-type fsfs] [--compatible-version VER] [--pre-1.{4,5,6}-compatible]` | Initialize a new FSFS repository (default format 8, shard size 1000). |
| `pack` | `gosvnadmin pack REPOS_PATH [-q] [-M MiB]` | Pack completed loose revision shards and revision-property shards in place (formats 4, 6, 7, 8). |
| `verify` | `gosvnadmin verify REPOS_PATH [-r LOWER[:UPPER]] [--metadata-only] [--skip-rep-cache] [-q] [-M MiB]` | Verify physical trailers/manifests, L2P/P2L indexes, trees, representations, revprops, and `rep-cache.db`. |
| `lstxns` | `gosvnadmin lstxns REPOS_PATH [-r MAX_BASE_REV]` | List uncommitted transaction names (including crashed/incomplete `.txn` directories). |
| `rmtxns` | `gosvnadmin rmtxns REPOS_PATH TXN_NAME... [-q]` | Purge uncommitted transactions and staged protorevs under lock coordination. |
| `hotcopy` | `gosvnadmin hotcopy REPOS_PATH NEW_REPOS_PATH [--incremental] [-q]` | Copy a consistent live snapshot of `db/`, `format`, `conf/`, `hooks/`, `locks/`, and `README.txt`. |
| `dump` | `gosvnadmin dump REPOS_PATH [-r LOWER[:UPPER]] [--incremental] [--deltas] [-F FILE] [-q] [-M MiB]` | Serialize repository revisions to portable dumpstream v2 (fulltext) or v3 (`--deltas`). |
| `load` | `gosvnadmin load REPOS_PATH [-r LOWER[:UPPER]] [--ignore-uuid \| --force-uuid] [--ignore-dates] [--parent-dir DIR] [--use-pre-commit-hook] [--use-post-commit-hook] [-F FILE] [-q] [-M MiB]` | Load a Subversion dumpstream into `REPOS_PATH`. |
| `setuuid` | `gosvnadmin setuuid REPOS_PATH [NEW_UUID]` | Replace the repository UUID (preserving format >= 7 instance IDs), or generate a fresh v4 UUID when omitted. |
| `lslocks` | `gosvnadmin lslocks REPOS_PATH [PATH-IN-REPOS]` | Print active repository locks at or beneath `PATH-IN-REPOS`. |
| `rmlocks` | `gosvnadmin rmlocks REPOS_PATH LOCKED_PATH... [-q]` | Unconditionally remove locks without running unlock hooks or checking lock ownership. |
| `setrevprop` | `gosvnadmin setrevprop REPOS_PATH (-r REV \| -t TXN) NAME FILE [--use-pre-revprop-change-hook] [--use-post-revprop-change-hook]` | Set an unversioned property on a revision or uncommitted transaction (`-` reads `stdin`, bounded to 16 MiB). |
| `delrevprop` | `gosvnadmin delrevprop REPOS_PATH (-r REV \| -t TXN) NAME [--use-pre-revprop-change-hook] [--use-post-revprop-change-hook]` | Delete an unversioned property from a revision or uncommitted transaction. |
| `info` | `gosvnadmin info REPOS_PATH` | Display repository UUID, revision count, format, compatible version, capabilities, sharding/packing status, and `fsfs.conf` path. |
| `help` (`?`, `h`) | `gosvnadmin help [SUBCOMMAND...]` | Print general or subcommand-specific usage. |

## Security & Operational Boundaries

- **Path confinement (`os.OpenRoot`) & accepted OS boundaries:** Repository storage (`db/`) and `hotcopy` wrapper directories (`conf/`, `hooks/`, `locks/`, `README.txt`) are accessed under `os.OpenRoot` confinement. Symbolic links inside `conf/`, `hooks/`, `locks/`, or `README.txt` are rejected with `E160004` (`SVN_ERR_FS_CORRUPT`) rather than followed or copied into a hotcopy destination. Administrator-managed wrapper files outside `db/` are assumed not to be hard-linked onto `db/write-lock` or `db/pack-lock` (accepted POSIX `fcntl(F_SETLK)` boundary; see `DESIGN.md` §6.3). For `load` and `setrevprop ... -`, `os.Stdin` is read synchronously; the first interrupt cancels `ctx` and restores default OS signal disposition so a subsequent signal terminates an idle pipe read immediately.
- **Read-only media verification (`--skip-rep-cache`):** By default, `go-svn` opens `db/rep-cache.db` through a single `O_RDWR` SQLite VFS mode per repository so read-only verification cannot drop concurrent in-process POSIX `fcntl(F_SETLK)` write locks on `close(2)`. When verifying a repository stored on read-only media where `rep-cache.db` cannot be opened read-write, pass `--skip-rep-cache` (or `--metadata-only`).
- **Intentional omissions:** Legacy Berkeley DB (`bdb` / `list-dblogs` / `recover`) and experimental `fsx` backends are out of scope; `gosvnadmin` targets FSFS formats 1–8 (read/verify/dump/hotcopy) and 6–8 (full write). `gosvnadmin load` remaps `Node-copyfrom-rev` headers across loaded/shifted histories while preserving node property bytes (including `svn:mergeinfo`) verbatim as recorded in the dumpstream without rewriting mergeinfo revision numbers or paths on shifted, `-r`, or `--parent-dir` imports.
