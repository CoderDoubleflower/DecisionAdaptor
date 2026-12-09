//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package keyring

import "os"

// Memory-only operation remains available on platforms without flock. Refuse
// persistent mode instead of allowing concurrent instances to corrupt state.
func acquireLock(string) (*os.File, error) { return nil, ErrPersistence }
func releaseLock(file *os.File) error      { return file.Close() }
