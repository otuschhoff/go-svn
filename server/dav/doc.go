// Package dav implements an Apache Subversion mod_dav_svn-compatible WebDAV,
// DeltaV (HTTPv1), and HTTPv2 server handler.
//
// # Protocol Coverage and Compatibility
//
// [Handler] serves single repositories (RootPath / SVNPath) and multi-repository
// collections (ParentPath / SVNParentPath) with wire-compatible XML responses,
// status codes, headers, lock tokens, and error payloads matching Apache
// Subversion 1.15.0:
//
//   - Discovery and reads: OPTIONS (HTTPv1 and HTTPv2 stub headers), PROPFIND
//     (Depth 0 and streaming O(1)-memory Depth 1 multistatus with committed
//     child lock headers), GET/HEAD (fulltext, svndiff0/1/2 delta, keyword
//     expansion, HTML/XSLT directory listings, and RFC 9110 §13.1.2 conditional
//     If-None-Match evaluation), and streaming REPORTs (update, switch, status,
//     diff, replay, log, list, file-revs, get-locations, get-location-segments,
//     get-deleted-rev, dated-rev, mergeinfo, inherited-props, and get-locks).
//   - Writes and locks: HTTPv2 POST /!svn/me skel transactions and HTTPv1
//     MKACTIVITY/CHECKOUT working resources, staged PUT (fulltext and svndiff
//     with base/result MD5 verification — verifying fulltext PUT base MD5s via
//     stored FSFS checksums without staging the prior fulltext, and honoring
//     Subversion's 32-zero-hex wildcard digest sentinel), MKCOL, COPY, DELETE,
//     atomic PROPPATCH (with bounded context-aware svn:mergeinfo validation and
//     detached rollback), MERGE commit publication, and LOCK/UNLOCK (matching
//     Apache httpd ap_find_token HTTP token boundaries across all
//     X-SVN-Options header lines and RFC 4918 multi-line Timeout headers).
//
// # Streaming, Pooling, and Security Invariants
//
//   - Pooled scratch buffers and 32 KiB streaming writers bound per-request
//     heap churn across PROPFIND, REPORT, directory GET, and PUT body staging.
//   - Control XML and skel request bodies are bounded (16 MiB default cap;
//     1,000,000 bytes for PROPFIND/PROPPATCH XML), returning 413 on overflow.
//   - Request Host headers are validated against RFC 3986 authority syntax
//     before constructing redirect or resource Location URLs, and panics or
//     post-commit stream errors abort cleanly without leaking credentials or
//     appending trailing error XML to partial responses.
package dav
