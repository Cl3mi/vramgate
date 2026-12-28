//go:build linux || darwin

package main

import "syscall"

// freeBytes is the space an unprivileged user may still write on the
// filesystem of path.
func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // G115: block counts and sizes are positive; the field types differ per OS
}
