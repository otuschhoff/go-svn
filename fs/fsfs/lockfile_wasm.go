package fsfs

import "os"

// Single-process WebAssembly hosts rely on withKeyedLock's in-process
// mutex. There is no cross-process advisory locking on these targets.
func lockFile(*os.File) error    { return nil }
func tryLockFile(*os.File) error { return nil }
func lockBusy(error) bool        { return false }
func unlockFile(*os.File) error  { return nil }
