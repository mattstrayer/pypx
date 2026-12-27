package isolate

import "os"

// preferAsOOMVictim makes the kernel pick this process first when a container
// runs out of memory. Raising the score needs no privilege. Without this the
// kernel kills the largest process in the container, which can be the API that
// started the child. A kernel without /proc leaves the process as it was.
func preferAsOOMVictim() {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
}
