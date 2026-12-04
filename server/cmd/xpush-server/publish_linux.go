package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// A concurrent first start or an existing dangling symlink must never be overwritten.
// Some filesystems (Docker Desktop bind mounts, FUSE, some NAS shares) reject
// RENAME_NOREPLACE or hard links, so fall back step by step.
func publishPEM(temp, path string) error {
	err := unix.Renameat2(unix.AT_FDCWD, temp, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	if !unsupported(err) {
		return err
	}
	if err = os.Link(temp, path); err == nil {
		return os.Remove(temp)
	}
	if !unsupported(err) {
		return err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return os.ErrExist
		}
		return err
	}
	return os.Rename(temp, path)
}

func unsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.EPERM) || errors.Is(err, unix.EXDEV)
}
