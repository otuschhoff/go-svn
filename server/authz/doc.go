// Package authz parses and evaluates Apache Subversion path-based authorization
// files (AuthzSVNAccessFile / authz-db and optional global groups-db).
//
// Derived from Apache Subversion 1.15.0 (subversion/libsvn_repos/authz*.c,
// Apache License 2.0) with full wire and behavioral parity:
//
//   - Section precedence and tie-breaking: repository-qualified rules override
//     unqualified rules on the exact same path pattern; among matching rules at
//     the longest matched path depth, the rule defined last in the file wins,
//     and multiple matching entries within one ACL combine via bitwise OR.
//   - Wildcard rules ([:glob:/path]): supports "*", "**", "?", leading-star
//     suffix globs ("*.secret"), trailing-star prefix globs ("release-*"), and
//     APR fnmatch patterns within the section-header grammar — note that
//     section headers terminate at the first "]" (matching Apache Subversion's
//     svn_config parser), so complete bracket character classes ("[...]")
//     cannot appear inside section names. Also reproduces Apache authz.c's
//     in-place segment-reversal behavior when suffix patterns are present at a
//     level.
//   - Two-stage pruning and caching: [Authz.Check] first evaluates precomputed
//     per-user/per-repository min/max bitmasks in O(1), then lazily builds and
//     caches per-(repo, user) pruned prefix tries (up to 256 entries via
//     flightlru) traversed with pooled zero-allocation scratch buffers.
//   - Defensive bounds: rule depth is capped at 1024 segments, input streams
//     are capped at 64 MiB so newline-free inputs cannot exhaust memory, and an
//     unparsed zero-value [Authz] always fails closed.
package authz
