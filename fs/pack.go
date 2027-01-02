package fs

import "context"

// PackAction identifies a shard-packing lifecycle event reported to
// [PackNotifyFunc], matching Apache Subversion's svn_fs_pack_notify_action_t.
type PackAction int

const (
	// PackActionStart is emitted before packing a revision shard.
	PackActionStart PackAction = iota
	// PackActionEnd is emitted after finishing a revision shard.
	PackActionEnd
	// PackActionStartRevprop is emitted before packing a revision-property shard.
	PackActionStartRevprop
	// PackActionEndRevprop is emitted after finishing a revision-property shard.
	PackActionEndRevprop
)

// Valid reports whether a is a recognized [PackAction] value.
func (a PackAction) Valid() bool {
	return a >= PackActionStart && a <= PackActionEndRevprop
}

// PackNotifyFunc receives progress callbacks while [Packer.Pack] packs shards.
// Returning a non-nil error aborts packing after the current step.
type PackNotifyFunc func(shard int64, action PackAction) error

// Packer is implemented by filesystems that support packing completed loose
// revision and revision-property shards in place (matching svn_fs_pack /
// svnadmin pack).
type Packer interface {
	Pack(ctx context.Context, notify PackNotifyFunc) error
}
