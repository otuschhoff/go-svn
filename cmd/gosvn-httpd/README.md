# gosvn-httpd

`gosvn-httpd` serves Subversion FSFS repositories over HTTP/HTTPS (WebDAV/DeltaV HTTPv1 and HTTPv2).

## Command-Line Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--listen ADDR` | `127.0.0.1:8080` | TCP listen address (`host:port`). |
| `--parent-path DIR` | | Directory of repositories (`SVNParentPath`). |
| `--root-path DIR` | | Single repository directory (`SVNPath`). |
| `--mount-path /PREFIX` | `/` | Decoded URL mount prefix (must start with `/`, clean, no wildcards). |
| `--location /PREFIX=KIND:DIR` | | Repeatable additional mount (`KIND` is `parent` or `repo`). |
| `--locations FILE` | | JSON location and redirect configuration file (`<= 16 MiB`). |
| `--authz-file PATH` | | Path-based authorization file (`AuthzSVNAccessFile`, or `^/path` in-repo). |
| `--password-file FILE` | | `htpasswd` file (bcrypt, `$apr1$`, or `{SHA}`) for HTTP Basic auth. |
| `--require-user` | `false` | Require Basic authentication for read methods as well as writes. |
| `--disable-v2` | `false` | Advertise HTTPv1 DeltaV discovery only (`SVNAdvertiseV2Protocol Off`). |
| `--max-request-size MiB` | `0` | Maximum HTTP request body size in MiB (`0` disables; control XML stays bounded). |
| `--max-concurrent-requests N` | `0` | Shed excess concurrent requests with `503 Service Unavailable` (`0` unlimited). |
| `--tls-cert FILE`, `--tls-key FILE` | | Enable HTTPS (enforces TLS 1.2+ and validates key pair before listening). |
| `--read-timeout`, `--write-timeout` | `0` | Optional `http.Server` read/write timeouts (`ReadHeaderTimeout` is `10s`, `IdleTimeout` is `60s`). |
| `-h`, `--help`, `--version` | | Print usage or version and exit `0` (usage errors exit `2`; runtime errors exit `1`). |

All locations share the process-wide FSFS caches (`16 MiB` by default). Set [the same cache flags as gosvnserve](../gosvnserve/README.md) on the command line, not per location: `-M`/`--memory-cache-size`, `--cache-txdeltas`, `--cache-fulltexts`, `--cache-nodeprops`, `--cache-revprops`, `--block-read`.

Use `--parent-path DIR --mount-path /svn` for a collection, or `--root-path DIR` for one repository. Repeated `--location /prefix=parent:DIR` or `--location /prefix=repo:DIR` mounts share the command-line authentication and authz settings. Duplicate mount prefixes (such as `/svn` and `/svn/`, or `/` and an empty `--mount-path`) and Go `ServeMux` wildcard metacharacters (`{`, `}`, `$`) are rejected at startup.

When `--password-file` is configured without `--require-user`, anonymous requests are allowed only for `GET`, `HEAD`, `PROPFIND`, `OPTIONS`, and `REPORT` (matching Apache Subversion's `<LimitExcept GET PROPFIND OPTIONS REPORT>` in `davautocheck.sh`), while `MOVE` and all mutating WebDAV methods require a valid non-empty Basic user.

## Multi-Location & Redirect JSON (`--locations`)

For independent per-mount policies, pass `--locations FILE`. This JSON file can also be used without `--root-path` / `--parent-path`. Example:

```json
{
  "Locations": [
    {"Prefix":"/public","Parent":"/srv/svn","Mode":"mixed","ListParentPath":true},
    {"Prefix":"/private","Parent":"/srv/svn","Mode":"user","AuthzFile":"^/authz"},
    {"Prefix":"/web","Mode":"plain"}
  ],
  "Redirects": [
    {"From":"/old/","To":"/public/","Status":301},
    {"From":"/moved-v2/","To":"/private/","Status":308}
  ]
}
```

```sh
gosvn-httpd --locations locations.json --authz-file /srv/authz --password-file /srv/users
```

Each DAV location needs a decoded URL `Prefix`, a repository `Parent` directory, a `Mode`, and an `AuthzFile` (defaults to `--authz-file`). Rules are read per request; `^/path` reads a file at HEAD **inside the selected repository**. Only use a path protected from untrusted commits. Missing or invalid rules deny access. JSON locations use their own mode instead of `--require-user`, inherit `--disable-v2` and `--max-request-size`, and omit the server signature.

| Mode | Policy |
| --- | --- |
| anonymous | No Basic provider. Ignore credentials and apply anonymous rules. |
| user, anonymous-off | Require valid-user with Satisfy All. Turning AuthzSVNAnonymous off has the same effect here. |
| mixed | Satisfy Any. Try anonymous access unless credentials were supplied; challenge if needed. |
| no-auth-when-anonymous | AuthzSVNNoAuthWhenAnonymousAllowed. Reproduces httpd 2.4's 500 when the anonymous check succeeds (upstream XFAIL). |
| group | Require authentication. If SVN rules deny access, fall back to `Group` in `GroupFile` (Apache `AuthGroupFile` syntax: `readers: alice bob "charlie smith"`, `#` comments, `\` line continuations, and merged duplicate group lines). This is **not** a group restriction on SVN grants. |
| any, all | Require valid-user OR/AND an exact RFC 9110 `Header` = `Value` match, subject to SVN rules. |
| plain | Non-DAV `OPTIONS` (`200 OK`, `Content-Length: 0`) and otherwise `404`. Only needs a prefix. |

Except for `anonymous` and `plain`, modes require `--password-file`, an `htpasswd` file with bcrypt, `$apr1$`, or `{SHA}` entries. The server checks for a changed password or group file via SHA-256 content digest at most every two seconds, coalescing concurrent reloads. If it cannot read or parse the updated file, it logs a sanitized single-line warning and retains the previous entries. After removing a user, make a request with that name: it must fail with `401`. Unsalted `{SHA}` hashes and plain HTTP are for isolated tests, not deployment; use bcrypt + `--tls-cert`/`--tls-key` in production.

Optional booleans: `Lowercase` folds ASCII for SVN rules only, `ListParentPath` enables a filtered parent index, and `DenyRecursiveRoot` implements `mod_dontdothat`'s `[recursive-actions] / = deny` for update and replay `REPORT`s.

Redirects run in order before authentication. `From` and `To` are clean literal decoded path prefixes (`/...`), not regular expressions. The first match replaces the prefix, preserving the suffix and query, with status `301`, `302`, `307`, or `308` (rejecting encoded `%2F` slashes, invalid `Host` headers, and protocol-relative `//` targets). This represents the anchored `prefix(.*)$` rules in Subversion 1.15.0's `davautocheck.sh:746-747` and `redirect_tests.py`.
