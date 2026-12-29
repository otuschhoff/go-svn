// Package delta implements Apache Subversion's streaming tree-delta editor
// model, xdelta text-delta generation and application, and svndiff0, svndiff1
// (zlib), and svndiff2 (LZ4) wire codecs (`libsvn_delta` 1.15.0).
//
// # Text-Delta Windows and Streaming Application
//
// A text delta transforms a byte stream (the source) into a reconstructed byte
// stream (the target) in bounded windows of at most [MaxWindowSize] (100 KiB)
// bytes:
//
//   - [Window] and [Op] represent source-view copies ([OpSource]), already-built
//     target-view copies including overlapping repeating patterns ([OpTarget]),
//     and window-local literal insertions ([OpNew]).
//   - [ApplyWindow] and [ApplyWindowInto] reconstruct a single target view in
//     memory; [Apply] streams a [WindowReader] against an [io.ReadSeeker] source
//     into an [io.Writer] while verifying the resulting MD5 checksum.
//   - [NewTxDeltaStream], [SendStream], [SendString], and [SendContents] compute
//     rolling-hash xdelta windows on demand using pooled 100 KiB scratch buffers
//     and flat source-index tables.
//
// # Wire Encoding (`svndiff0`, `svndiff1`, `svndiff2`)
//
//   - [NewDecoder] and [NewSvndiffReader] parse and validate `SVN\x00`
//     (uncompressed), `SVN\x01` (zlib-compressed sections), and `SVN\x02`
//     (LZ4-compressed sections) streams, enforcing [MaxWindowSize], instruction
//     bounds, and non-backwards-sliding source views.
//   - [NewEncoder] and [NewSvndiffWriter] serialize validated windows, coalescing
//     each window into a single [io.Writer.Write] call for framed transports.
//
// # Tree-Delta Editors, Composition, and Path Driving
//
//   - [Editor], [DirEditor], and [FileEditor] model Subversion's depth-first
//     hierarchical tree-edit protocol (`svn_delta_editor_t`), terminated by
//     `CloseEdit` or `AbortEdit`.
//   - [Cancel] checks context cancellation before delegating operations while
//     allowing `AbortEdit` cleanup through; [DepthFilter] restricts edits to a
//     requested [svn.Depth] and optional target path; [Compose] fans edits out
//     to multiple editors; [Trace] writes line-oriented diagnostics; and [Noop]
//     discards all edits.
//   - [PathDriver] and [PathDriverRevisions] sort relative paths in Subversion
//     subtree order (`svn_path_compare_paths`), opening and closing intermediate
//     parent directories automatically around a [PathDriverFunc] callback.
//   - [TreeBuilder] and [TreeNode] materialize editor streams into an in-memory
//     directory/file snapshot suitable for tests and lightweight embedders.
package delta
