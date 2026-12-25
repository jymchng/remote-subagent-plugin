//go:build linux

package discover

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// procStartTicks returns field 22 of /proc/<pid>/stat: the process start time in clock
// ticks since boot. Claude records the same number, as a decimal string, in the session
// file's "procStart". Cross-checked on this host against the golden file: procStart
// 429124733 ticks at 100 Hz is btime + 4291247 s, within 4 s of the file's startedAt. It is the pair (pid, start time) that
// identifies a process, so a reused pid has a different value.
//
// The comm field (2) is in parentheses and may contain spaces and ')', so parsing starts
// after the LAST ')'. The first field after it is field 3 (state); field 22 is therefore
// index 19 of the remainder.
//
// It reads /proc/<pid>/task/<pid>/stat, the same line for the main thread alone: for /proc/<pid>/stat the kernel adds up
// the times of all threads, which a full check does not need and which costs a tenth more with a dozen of them.
func procStartTicks(procRoot string, pid int) (uint64, error) {
	p := strconv.Itoa(pid)
	t, err := statStart(procRoot, p, "/task/", p)
	if err == syscall.ENOENT {
		return statStart(procRoot, p)
	}
	return t, err
}

func statStart(procRoot string, parts ...string) (uint64, error) {
	var path [128]byte
	n := copy(path[:], procRoot)
	path[n] = '/'
	n++
	for _, p := range parts {
		n += copy(path[n:], p)
	}
	n += copy(path[n:], "/stat")
	// Raw open/read/close into a stack buffer: this is the hot loop of every scan, and
	// os.ReadFile adds an fstat, a second read and allocations per file. /proc stat
	// lines are well under 1 KiB.
	fd, err := syscall.Open(string(path[:n]), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	var buf [1024]byte
	m, err := syscall.Read(fd, buf[:])
	syscall.Close(fd)
	if err != nil {
		return 0, err
	}
	return parseStatStart(buf[:m])
}

// procIsClaude reports whether pid is a Claude Code process, from /proc/<pid>/exe and
// /proc/<pid>/cmdline.
func procIsClaude(procRoot string, pid int) bool {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	exe, _ := os.Readlink(filepath.Join(dir, "exe"))
	var argv []string
	if b, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil {
		argv = strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	}
	return looksLikeClaude(exe, argv)
}

// pidAlive tests that the process exists: one kill(2) with signal 0, which sends nothing and costs a third of a stat in
// /proc. With another procRoot (tests), that <procRoot>/<pid> exists.
func pidAlive(procRoot string, pid int) bool {
	if procRoot == "/proc" {
		err := syscall.Kill(pid, 0)
		return err == nil || err == syscall.EPERM
	}
	var path [96]byte
	n := copy(path[:], procRoot)
	path[n] = '/'
	n++
	n += copy(path[n:], strconv.Itoa(pid))
	var st syscall.Stat_t
	return syscall.Stat(string(path[:n]), &st) == nil
}
