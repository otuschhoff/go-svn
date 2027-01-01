//go:build gosvn_no_modernc || js || wasip1

package fsfs

import (
	"context"
	"fmt"
	"net/url"
	"os"
)

//nolint:gochecknoglobals // stub test hook when built without modernc.org/sqlite
var repCacheVFSTestHook func(cleanName string, isMainDB bool) func()

func normalizeSQLiteURIPath(name string) string {
	if len(name) >= 3 && (name[0] == '/' || name[0] == '\\') &&
		((name[1] >= 'A' && name[1] <= 'Z') || (name[1] >= 'a' && name[1] <= 'z')) &&
		name[2] == ':' {
		return name[1:]
	}
	return name
}

// registerRepCacheTarget is used when built with -tags gosvn_no_modernc or on
// js/wasip1 targets where modernc.org/sqlite/vfs is unavailable; callers supply
// their own database/sql driver, and repCacheConnector applies pre/post
// os.OpenRoot.Lstat + os.SameFile checks around Connect and before BeginTx
// (see OpenOptions.RepCacheDriver).
func registerRepCacheTarget(_ *url.URL, driverName, _, _ string, _ os.FileInfo) (string, func() error, error) {
	return "driver:" + driverName, func() error { return nil }, nil
}

func migrateWALRepCacheLocked(_ context.Context, _ url.URL, _, _ string, _ os.FileInfo) error {
	return nil
}

func classifyRepCacheConnectErr(path string, connectErr error) error {
	return fmt.Errorf("connect representation cache %s: %w", path, connectErr)
}

func closeRetainedDBHandle(_ string, f *os.File) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close retained db handle: %w", err)
	}
	return nil
}
