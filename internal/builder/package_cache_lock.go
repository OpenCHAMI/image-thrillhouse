// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// The lock is outside the package manager's own cache locks. A busy cache is treated as a
// miss, so jobs can proceed in parallel. Never unlink a live lock file.
func tryPackageCacheLock(dir string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".thrillhouse.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return lock, nil
}
