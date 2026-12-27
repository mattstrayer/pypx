// Command child is the process the isolate tests start. Its first argument picks
// what it does wrong, or right. It is built by the tests without the race
// detector, which maps address space that a memory limit would refuse.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pypx/api/internal/isolate"
)

func main() {
	mode, rest := os.Args[1], os.Args[2:]
	if mode == "limited" {
		// limited MiB CPU_SECONDS mode...: the limits the server's worker puts on itself
		mib, _ := strconv.ParseUint(rest[0], 10, 64)
		cpu, _ := strconv.Atoi(rest[1])
		if err := isolate.Apply(isolate.Limits{Memory: mib << 20, CPU: time.Duration(cpu) * time.Second}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(70)
		}
		mode, rest = rest[2], rest[3:]
	}
	switch mode {
	case "pid":
		fmt.Println(os.Getpid())
		time.Sleep(time.Minute)
	case "env":
		fmt.Print(strings.Join(os.Environ(), "\n"))
	case "oom-score":
		b, _ := os.ReadFile("/proc/self/oom_score_adj")
		fmt.Print(strings.TrimSpace(string(b)))
	case "exit":
		code, _ := strconv.Atoi(rest[0])
		fmt.Fprintln(os.Stderr, "stopping on request")
		os.Exit(code)
	case "hog":
		// Grow by 2 MiB every 2 ms, which the process's own check notices in time. It
		// gives up at 1 GiB, so a test run on a machine that enforces no limit does
		// not hold that machine's memory for long.
		var held [][]byte
		for len(held) < 512 {
			b := make([]byte, 2<<20)
			for i := 0; i < len(b); i += 4096 {
				b[i] = 1
			}
			held = append(held, b)
			time.Sleep(2 * time.Millisecond)
		}
		fmt.Fprintln(os.Stderr, "held 1 GiB without being stopped")
		os.Exit(3)
	case "hog-at-once":
		// One allocation past any limit used here. The collector or the kernel stops it.
		b := make([]byte, 1<<30)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		fmt.Fprintln(os.Stderr, "held 1 GiB without being stopped")
		os.Exit(3)
	case "spin":
		for i := 0; i < 4; i++ {
			go func() {
				for {
				}
			}()
		}
		select {}
	case "stack":
		debug.SetMaxStack(1 << 20)
		fmt.Println(recurse(0))
	case "flood":
		// A child that survives its closed pipe is stopped only by the kill.
		signal.Ignore(syscall.SIGPIPE)
		buf := make([]byte, 64<<10)
		for {
			if _, err := os.Stdout.Write(buf); err != nil {
				time.Sleep(time.Minute)
				os.Exit(1)
			}
		}
	case "stderr-flood":
		for i := 0; i < 5000; i++ {
			fmt.Fprintf(os.Stderr, "line %04d of a long log\n", i)
		}
		os.Exit(1)
	case "framed":
		// framed ANNOUNCED WRITTEN: announce one length and write another.
		announced, _ := strconv.ParseUint(rest[0], 10, 64)
		written, _ := strconv.Atoi(rest[1])
		var header [isolate.FrameHeader]byte
		binary.BigEndian.PutUint64(header[:], announced)
		os.Stdout.Write(header[:])
		os.Stdout.Write([]byte(strings.Repeat("x", written)))
	default:
		fmt.Fprintln(os.Stderr, "unknown mode", mode)
		os.Exit(64)
	}
}

func recurse(n int) int {
	var pad [128]byte
	pad[n%128] = byte(n)
	return recurse(n+1) + int(pad[0])
}
