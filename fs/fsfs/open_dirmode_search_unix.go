//go:build darwin || freebsd || solaris || aix

package fsfs

import "golang.org/x/sys/unix"

// openNoFollowDirMode traverses confined ancestor directories using search-only
// permission so mode 0111 shards remain accessible without directory-read bits.
const (
	openNoFollowDirMode       = unix.O_SEARCH | unix.O_DIRECTORY
	supportsSearchOnlyDirOpen = true
)
