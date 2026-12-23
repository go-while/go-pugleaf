package nntp

import (
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"time"
)

var combined = strings.Contains(os.Getenv("OH_OPT"), "c")
var pin = strings.Contains(os.Getenv("OH_OPT"), "p")
var nextCore atomic.Uint32

func pinIngress() func() {
	runtime.LockOSThread()
	var original, one unix.CPUSet
	if err := unix.SchedGetaffinity(0, &original); err != nil {
		panic(err)
	}
	n := int(nextCore.Add(1)-1) % original.Count()
	for i := 0; i < 1024; i++ {
		if original.IsSet(i) {
			if n == 0 {
				one.Set(i)
				break
			}
			n--
		}
	}
	if err := unix.SchedSetaffinity(0, &one); err != nil {
		panic(err)
	}
	return func() {
		if err := unix.SchedSetaffinity(0, &original); err != nil {
			panic(err)
		}
		runtime.UnlockOSThread()
	}
}

func init() {
	if !strings.Contains(os.Getenv("OH_OPT"), "i") || os.Getenv("HIST_SOCKET") == "" {
		return
	}
	go func() {
		for _, name := range []string{"ready0", "ready1"} {
			for {
				if _, err := os.Stat(filepath.Join(os.Getenv("PAIR"), name)); err == nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
		dir := os.Getenv("TMPDIR")
		cpu, err := os.Create(filepath.Join(dir, "relay.prof"))
		if err != nil {
			panic(err)
		}
		if err = pprof.StartCPUProfile(cpu); err != nil {
			panic(err)
		}
		time.Sleep(3 * time.Second)
		pprof.StopCPUProfile()
		if err = cpu.Close(); err != nil {
			panic(err)
		}
	}()
}
