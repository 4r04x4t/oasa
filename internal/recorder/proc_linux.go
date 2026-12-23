//go:build linux

package recorder

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// clockTicks is USER_HZ, which is 100 on all mainstream Linux platforms.
const clockTicks = 100

// processCPU returns the CPU time a process has used so far.
func processCPU(pid int) (time.Duration, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	// The command name is in parentheses and may contain spaces.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, errors.New("unreadable process statistics")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 13 {
		return 0, errors.New("unreadable process statistics")
	}
	user, err1 := strconv.ParseInt(fields[11], 10, 64)
	system, err2 := strconv.ParseInt(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, errors.New("unreadable process statistics")
	}
	return time.Duration(user+system) * time.Second / clockTicks, nil
}

// tieToParent makes the kernel kill cmd when this process dies without
// stopping it (SIGKILL, out of memory, a panic): FFmpeg does not end when its
// progress pipe breaks and would go on recording beside its successor. The
// signal is sent when the thread that started cmd exits, so the calling
// goroutine keeps its thread until it calls release, after cmd has ended.
func tieToParent(cmd *exec.Cmd) (release func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	runtime.LockOSThread()
	return runtime.UnlockOSThread
}
