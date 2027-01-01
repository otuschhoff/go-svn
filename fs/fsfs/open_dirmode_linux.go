//go:build linux

package fsfs

import "golang.org/x/sys/unix"

// openNoFollowDirMode traverses confined ancestor directories without requiring
// read permission on search-only (mode 0111) shards while still enforcing
// O_DIRECTORY and O_NOFOLLOW at each segment; the kernel checks execute/search
// permission on the resulting descriptor when resolving the next *at lookup.
const (
	openNoFollowDirMode       = unix.O_PATH | unix.O_DIRECTORY
	supportsSearchOnlyDirOpen = true
)
