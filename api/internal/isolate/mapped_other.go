//go:build !linux

package isolate

// mappedData is the kernel's count of a process's data, which only Linux limits.
func mappedData() uint64 { return 0 }
