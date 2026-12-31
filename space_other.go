//go:build !windows

package main

import "syscall"

// diskSpace returns the free and total bytes of the drive that holds path.
func diskSpace(path string) (free, capacity int64, ok bool) {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil || s.Blocks == 0 {
		return 0, 0, false
	}
	block := uint64(s.Bsize)
	return int64(uint64(s.Bavail) * block), int64(uint64(s.Blocks) * block), true
}
