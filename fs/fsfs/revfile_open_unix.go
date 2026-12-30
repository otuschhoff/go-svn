//go:build !windows && !js && !wasip1

package fsfs

import (
	"os"

	"golang.org/x/sys/unix"
)

const openRevFileFlags = os.O_RDONLY | unix.O_NONBLOCK
