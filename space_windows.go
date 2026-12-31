package main

import "golang.org/x/sys/windows"

// diskSpace returns the free and total bytes of the drive that holds path.
func diskSpace(path string) (free, capacity int64, ok bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, false
	}
	var available, total uint64
	if windows.GetDiskFreeSpaceEx(p, &available, &total, nil) != nil || total == 0 {
		return 0, 0, false
	}
	return int64(available), int64(total), true
}
