// Package server provides shared repository location, configuration loading,
// content-addressed parse caching, and URL credential sanitization for
// go-svn's svnserve (server/svnproto) and WebDAV HTTPv1/HTTPv2 (server/dav)
// server front-ends.
//
// # Repository Location and Credential Safety
//
// [Locator.Locate] resolves svn:// and svn+<tunnel>:// URLs under a configured
// filesystem root (optionally honoring --virtual-host authorities) while
// enforcing path-traversal checks and masking embedded userinfo passwords via
// [RedactURLPassword]. Inputs that mix '@' with '?' or '#' before the first '/'
// after "://" are rejected via [HasAmbiguousUserinfo] so Subversion's '/'
// authority scan and RFC 3986 §3.2 never disagree on credential boundaries.
//
// # Coalesced Configuration, Password, and Authz Caching
//
// [LoadRepoConfig] and [LoadAuthzFile] read disk and in-repository ("^/" and
// file://) configuration artifacts into pooled buffers capped at 16 MiB, key
// immutable parsed results by SHA-256 content digest (plus mtime for disk
// files), and coalesce concurrent cache misses with [context.Context]
// cancellation propagation — retrying cleanly when an in-flight leader's
// context cancels or times out while surviving callers remain active.
package server
