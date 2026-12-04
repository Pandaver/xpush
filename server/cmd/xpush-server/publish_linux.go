package main

import "golang.org/x/sys/unix"

// A concurrent first start or an existing dangling symlink must never be overwritten.
func publishPEM(temp, path string) error {
	return unix.Renameat2(unix.AT_FDCWD, temp, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
}
