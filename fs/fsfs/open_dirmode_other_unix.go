//go:build !windows && !js && !wasip1 && !linux && !darwin && !freebsd && !solaris && !aix

package fsfs

import (
	"os"

	"golang.org/x/sys/unix"
)

const (
	openNoFollowDirMode       = os.O_RDONLY | unix.O_DIRECTORY
	supportsSearchOnlyDirOpen = false
)
