package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

var getProcessMemoryInfo = syscall.NewLazyDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

// peakMemory returns the peak working set of this process. The separate
// WebView2 processes that draw the window are not included.
func peakMemory() string {
	// PROCESS_MEMORY_COUNTERS
	var c struct {
		cb, pageFaultCount uint32
		peakWorkingSetSize uintptr
		rest               [7]uintptr
	}
	c.cb = uint32(unsafe.Sizeof(c))
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		return "unknown"
	}
	ok, _, _ := getProcessMemoryInfo.Call(uintptr(process), uintptr(unsafe.Pointer(&c)), uintptr(c.cb))
	if ok == 0 {
		return "unknown"
	}
	return fmt.Sprintf("%d MB", c.peakWorkingSetSize>>20)
}
