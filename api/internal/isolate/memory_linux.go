package isolate

import "syscall"

// limitMemory uses RLIMIT_DATA, which since Linux 4.7 counts the private
// writable mappings: the heap and everything else the process allocates.
// RLIMIT_AS would also count the large address ranges the Go runtime reserves and
// never uses, and a process under a limit near its real use fails at startup.
func limitMemory(bytes uint64) error {
	return syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: bytes, Max: bytes})
}
