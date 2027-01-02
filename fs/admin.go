package fs

import (
	"context"

	"github.com/otuschhoff/go-svn/svn"
)

// VerifyOptions configures [FullVerifier.VerifyWithOptions] (matching
// Apache Subversion's svn_fs_verify / svnadmin verify flags).
type VerifyOptions struct {
	// MetadataOnly restricts verification to revision trailers/pack manifests
	// (physical addressing) or L2P/P2L indexes (logical addressing), skipping
	// full tree, representation stream, revprop, and rep-cache walks.
	MetadataOnly bool

	// SkipRepCache skips walking and re-hashing db/rep-cache.db entries inside
	// the requested revision range.
	SkipRepCache bool

	// Notify, if non-nil, is invoked after each verified revision. Returning a
	// non-nil error aborts verification.
	Notify func(revision svn.Revnum) error
}

// FullVerifier is implemented by filesystems that support comprehensive
// uncached verification of revision metadata, changed-path lists, node-revision
// DAGs, representation checksums/delta chains, revision properties, and
// representation-cache entries over an inclusive range start..end.
type FullVerifier interface {
	VerifyWithOptions(ctx context.Context, start, end svn.Revnum, opts VerifyOptions) error
}

// TxnAdmin is implemented by filesystems that support enumerating and purging
// uncommitted repository transactions (matching svn_fs_list_transactions /
// svnadmin lstxns and rmtxns).
type TxnAdmin interface {
	ListTransactions(ctx context.Context) ([]string, error)
	PurgeTransactions(ctx context.Context, names []string) error
}

// HotcopyOptions configures [Hotcopier.Hotcopy] (matching svn_fs_hotcopy3).
type HotcopyOptions struct {
	// Incremental updates an existing hotcopy destination sharing the same
	// format and repository UUID instead of requiring a non-existent target.
	Incremental bool
}

// Hotcopier is implemented by filesystems that support live snapshot copying
// of the repository filesystem layer (db/ and top-level format, matching
// Apache Subversion's svn_fs_hotcopy3; repository-level hooks/ and conf/
// belong to the repos wrapper layer) to dstPath without blocking concurrent
// readers or writers beyond normal atomic metadata snapshots.
type Hotcopier interface {
	Hotcopy(ctx context.Context, dstPath string, opts HotcopyOptions) error
}
