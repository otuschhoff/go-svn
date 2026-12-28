// Package userdb loads Subversion svnserve password databases, verifies RFC 2195
// CRAM-MD5 authentication responses, and provides Apache htpasswd verifiers for
// HTTP Basic authentication.
//
// # CRAM-MD5 and svnserve Password Databases
//
// [Parse] and [Load] read INI-style svnserve password files ([users] section)
// with sanitized syntax errors that never echo raw password lines, enforcing
// regular-file checks and a 16 MiB size ceiling. [Challenge], [DB.VerifyCRAM],
// and [DB.VerifyCRAMResponse] implement Subversion 1.15.0's cram.c wire
// semantics using constant-time digest comparison and bounded input sizes.
//
// # Apache htpasswd Verifiers and Coalesced Stretch Caching
//
// [HTPasswdFile] parses Apache htpasswd files supporting bcrypt ($2a$, $2b$,
// $2y$), APR1-MD5 ($apr1$), and legacy {SHA} digests, matching Apache httpd
// mod_authn_file's top-down scan:
//
//   - Only the first entry for a given username is considered; a disabled or
//     malformed leading entry (such as "alice:!", "alice:*", or an invalid
//     bcrypt/$apr1$/{SHA} digest) is rejected at parse time while still
//     recording the username so it cannot be re-enabled by a later duplicate
//     line.
//   - Optional trailing colon-delimited fields ("user:hash:comment") are
//     ignored after the password hash field.
//   - Usernames containing ASCII control characters and passwords exceeding
//     4096 bytes are rejected before any hash computation.
//
// Concurrent verifications of stretched hashes (bcrypt and $apr1$) are
// coalesced via an internal SHA-256-keyed flightlru shard that caches only
// positive matches (cost=1); invalid credentials return cost=0 so failed
// guesses are never cached, cannot evict valid entries, and always pay full
// stretch cost.
package userdb
