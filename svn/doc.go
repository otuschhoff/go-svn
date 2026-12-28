// Package svn defines Layer-0 Subversion domain types, revision specifiers,
// depth and node-kind enumerations, checksums, timestamps, property maps, and
// error codes shared across every go-svn package.
//
// As the foundational layer of the module dependency hierarchy, package svn
// imports only the Go standard library and carries no OS, filesystem, SQL, or
// wire-transport state.
//
// # Error Model
//
// Subversion errors are represented at two allocation tiers:
//
//   - [Code] is a 32-bit Apache Subversion or APR error number (such as
//     [ErrFSNotFound] = 160013) that implements the standard error interface as
//     a value type with zero heap allocations.
//   - [Error] pairs a [Code] with an optional context message and underlying
//     child error ([NewError], [Wrap], [Trace]). [*Error.Is] matches either a
//     bare [Code] or another [*Error] carrying the same [Code], and
//     [ErrorCode] extracts the outermost Subversion code from an arbitrary
//     wrapped error chain while safely ignoring nil and typed-nil errors.
//
// # Checksums, Timestamps, and Revisions
//
//   - [Checksum] supports MD5, SHA-1, and 32-bit FNV-1a ([ChecksumMD5],
//     [ChecksumSHA1], [ChecksumFNV1a32]), including Subversion's serialized
//     wire/on-disk prefixes ("$md5 $..." with its trailing space, "$sha1$...",
//     and "$fnv1$...").
//   - [FormatDate] and [ParseDate] convert between [time.Time] and canonical
//     Subversion UTC microsecond timestamps ("YYYY-MM-DDTHH:MM:SS.ffffffZ"),
//     while also accepting pre-0.14 legacy human-readable repository dates.
//   - [ParseRevision] and [ParseRevisionRange] parse numeric revisions,
//     case-insensitive keywords (HEAD, BASE, COMMITTED, PREV/PREVIOUS,
//     WORKING), and "{DATE}" specifications.
package svn
