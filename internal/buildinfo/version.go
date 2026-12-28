// Package buildinfo provides the semantic version embedded in go-svn binaries.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Version is the semantic version of go-svn, overridable via -ldflags -X.
//
//nolint:gochecknoglobals // link-time version variable for -ldflags -X
var Version = "0.3.0"

// String returns the effective semantic version without a leading "v".
func String() string {
	if Version != "" {
		return strings.TrimPrefix(Version, "v")
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "0.3.0"
}
