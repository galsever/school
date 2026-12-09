package core

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// limitChildMemory caps the child's writable memory (RLIMIT_DATA: the Go heap counts, its reserved address
// space does not) and its address space to what it has now plus twice that cap.
func limitChildMemory(max uint64) error {
	if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: max, Max: max}); err != nil {
		return err
	}
	if vm := vmSize(); vm > 0 {
		as := vm + 2*max
		if err := syscall.Setrlimit(syscall.RLIMIT_AS, &syscall.Rlimit{Cur: as, Max: as}); err != nil {
			return err
		}
	}
	return nil
}

// vmSize is the process's address space now in bytes (0 when unknown).
func vmSize() uint64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "VmSize:"); ok {
			kb, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
			if err != nil {
				return 0
			}
			return kb << 10
		}
	}
	return 0
}

// setChildAttrs kills the child with the server.
func setChildAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
