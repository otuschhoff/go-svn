# gosvn-httpd locations

All locations share the process-wide FSFS caches (16 MiB by default). Set [the same cache flags as gosvnserve](../gosvnserve/README.md) on the command line, not per location: `-M`/`--memory-cache-size`, `--cache-txdeltas`, `--cache-fulltexts`, `--cache-nodeprops`, `--cache-revprops`, `--block-read`.

Use `--parent-path DIR --mount-path /svn` for a collection, or `--root-path DIR` for one repository. Repeated `--location /prefix=parent:DIR` or `--location /prefix=repo:DIR` mounts share the command-line authentication and authz settings.

For independent policies, add `--locations FILE`. This JSON file can also be used without the other mounts. Example:

```json
{
  "Locations": [
    {"Prefix":"/public","Parent":"/srv/svn","Mode":"mixed","ListParentPath":true},
    {"Prefix":"/private","Parent":"/srv/svn","Mode":"user","AuthzFile":"^/authz"},
    {"Prefix":"/web","Mode":"plain"}
  ],
  "Redirects": [
    {"From":"/old/","To":"/public/","Status":301}
  ]
}
```

```sh
gosvn-httpd --locations locations.json --authz-file /srv/authz --password-file /srv/users
```

Each DAV location needs a decoded URL `Prefix`, a repository `Parent` directory, a `Mode`, and an `AuthzFile` (defaults to `--authz-file`). Rules are read per request; `^/path` reads a file at HEAD **inside the selected repository**. Only use a path protected from untrusted commits. Missing or invalid rules deny access. JSON locations use their own mode instead of `--require-user`, inherit `--disable-v2`, and omit the server signature.

| Mode | Policy |
| --- | --- |
| anonymous | No Basic provider. Ignore credentials and apply anonymous rules. |
| user, anonymous-off | Require valid-user with Satisfy All. Turning AuthzSVNAnonymous off has the same effect here. |
| mixed | Satisfy Any. Try anonymous access unless credentials were supplied; challenge if needed. |
| no-auth-when-anonymous | AuthzSVNNoAuthWhenAnonymousAllowed. Reproduces httpd 2.4's 500 when the anonymous check succeeds (upstream XFAIL). |
| group | Require authentication. If SVN rules deny access, fall back to `Group` in `GroupFile` (lines like `readers: alice bob`). This is **not** a group restriction on SVN grants. |
| any, all | Require valid-user OR/AND an exact `Header` = `Value` match, subject to SVN rules. |
| plain | Non-DAV OPTIONS and otherwise 404. Only needs a prefix. |

Except for anonymous and plain, modes require `--password-file`, an htpasswd file with bcrypt, `$apr1$` or `{SHA}` entries. The server looks for a changed password file when a user logs in, and for a changed group file when it needs the group, at most every two seconds. If it cannot read the new file, it logs the error and keeps the previous entries. After removing a user, make a request with that name: it must fail with 401. The unsalted `{SHA}` hashes and plain HTTP are for isolated tests, not deployment.

Optional booleans: `Lowercase` folds ASCII for SVN rules only, `ListParentPath` enables a filtered parent index, and `DenyRecursiveRoot` implements mod_dontdothat's `[recursive-actions] / = deny` for update and replay REPORTs.

Redirects run in order before authentication. `From` and `To` are literal decoded path prefixes, not regular expressions. The first match replaces the prefix, preserving the suffix and query, with status 301 or 302. This represents the anchored `prefix(.*)$` rules in Subversion 1.15.0's `davautocheck.sh:746-747`.
