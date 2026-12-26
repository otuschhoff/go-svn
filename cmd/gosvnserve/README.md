# gosvnserve

```sh
CGO_ENABLED=0 go build ./cmd/gosvnserve
./gosvnserve -d --listen-host 127.0.0.1 -r /srv/svn
svn checkout svn://127.0.0.1/myrepo
```

On Windows, from an elevated **cmd.exe**, register the executable with absolute paths (example paths contain no spaces):

```bat
sc.exe create svnserve binPath= "C:\bin\gosvnserve.exe --service -r C:\repos --listen-host 127.0.0.1" start= demand obj= "NT AUTHORITY\LocalService"
sc.exe start svnserve
sc.exe stop svnserve
```

Grant the service account access to the executable, repository tree and configured log files. Do not run `--service` directly from a console. SCM stop closes the listener (`svnserve.c:191–194,1143–1190,1290–1296`).

`-d` **always stays in the foreground**. Use a process supervisor rather than expecting a fork. Specify `-r` and a listen address explicitly: the defaults are `/` and all IPv4 interfaces. As with svnserve, only put trusted repositories and symlinks under the root. `svn://` is not encrypted. For SSH, install a trusted server-side wrapper that runs `gosvnserve -t -r /srv/svn`; never let an untrusted caller choose `--tunnel-user`.

## Compatibility

References below are to Apache Subversion 1.15.0 `subversion/svnserve/` unless noted. Option names and modes follow `svnserve.c:239–425, 787–1134` (`svnserve__options`, `sub_main`). Use separate short flags and separate option arguments, or `--name=value`.

| Options | Behavior |
| --- | --- |
| `-d/--daemon`, `--foreground`, `-X/--listen-once` | Foreground TCP daemon or one accepted connection. No daemonization (`svnserve.c:1267`). |
| `-i/--inetd`, `-t/--tunnel`, `--tunnel-user` | One stdin/stdout connection. Only `-t` supplies an EXTERNAL identity, defaulting to the current OS user. |
| `-r/--root`, `--virtual-host`, `--config-file` | Repository locator, optional URL authority prefix, required override file if specified. Config is read per connection (`serve.c:3886–4018`). |
| `-R/--read-only` | Downgrade both write levels to read before authentication. No-access stays denied; path authz still applies (`serve.c:541–567`). |
| `--listen-host`, `--listen-port`, `-6/--prefer-ipv6` | Port 3690; prefer IPv4 unless `-6`. Accept IPv6 literals, including bracketed addresses. |
| `--pid-file`, `--log-file` | Replace PID file at listener startup; leave it on exit. Append PID, UTC timestamp, host, user, repository and command or `ERR - 0 code message`. Log command names and safe diagnostics, not client arguments or raw errors (`svnserve.c:683`, `serve.c:155–181`, `logger.c:74–166`). |
| `-c/--compression` | Clamp to 0–9, default 5. Zero omits compressed capabilities; svndiff1 uses zlib levels, svndiff2 uses LZ4 (`serve.c:2886, 4242`). |
| `--max-request-size`, `--max-response-size` | MiB per incoming tuple or outgoing command, defaults 16/0; zero disables the respective wire limit. Over-limit streams terminate. Independent decoder safety limits remain, including 64 KiB of control-message strings and 64 MiB per string (`../libsvn_ra_svn/marshal.c:349–379, 1243, 1920`). |
| `--handshake-timeout`, `--idle-timeout`, `--write-timeout` | Go durations (e.g. `30s`, `5m`), TCP only. Total time from greeting through initial authentication, time per subsequent read, and time per write respectively. All default to zero (disabled). |
| `--max-auth-attempts` | Maximum mechanism selections per authentication exchange, including retries. Disconnect after the last failed attempt. Default zero (unlimited). |
| `-T/--threads`, `--single-thread`, `--max-threads` | Goroutines by default, for any number of clients, like the forking mode of svnserve. `-T` allows 256 clients, `--single-thread` one, `--max-threads` the given number (minimum 1). An idle client counts too, so with a limit also set `--handshake-timeout` and `--idle-timeout`. |
| `-M`, `--memory-cache-size` | Shared FSFS read cache budget in MiB (default 16, including library and HTTP server). Zero selects small on-demand caches capped at 4 MiB. This is an estimated retained-data budget, not an RSS limit. |
| `--cache-txdeltas`, `--cache-fulltexts`, `--cache-nodeprops` | yes/no, default yes. Cache small encoded svndiffs, verified file contents and parsed node properties respectively. |
| `--cache-revprops`, `--block-read` | yes/no, default no. Reuse decoded revprop packs only for identical on-disk bytes; unpacked properties are read fresh. Read adjacent logical FSFS records in blocks (parse on demand). |
| `--min-threads`, `--client-speed` | Accepted and ignored. No APR worker pool or network tuning. Apache spells the thread options `--min-threads` and `--max-threads`. |
| `-q/--quiet`, `--version`, `-h/--help` | Quiet version/one-shot output, Go program version and usage. |
| `--service` | Windows only. Run under the Service Control Manager (SCM), instead of any other mode. |

These four optional limits extend Apache svnserve. The equivalent `svnproto.Server` fields are `HandshakeTimeout`, `IdleTimeout`, `WriteTimeout` and `MaxAuthAttempts`. Unlike Apache's disk-backed reporter, in-memory reports have a 64 MiB safety budget (128 bytes per entry plus target, path, URL and token lengths). Editor tuples allow 4096 items and 64 MiB of string data regardless of the wire limit.

SIGINT and SIGTERM cancel connections and wait up to five seconds for shutdown. There is no special SIGHUP reload handler (`svnserve.c:1271–1283, 1361–1362`).
