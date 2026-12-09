package discover

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
)

// looksLikeClaude decides from a resolved /proc/<pid>/exe target and the argv of a process
// whether it is a Claude Code process. Claude Code installs versioned binaries such as
// ~/.local/share/claude/versions/2.1.339 (so the exe base name is the version, and the
// process name in /proc/<pid>/comm is too), while argv[0] stays "claude". A process counts
// as claude if any of these hold:
//
//   - argv[0] has base name "claude";
//   - the exe base name contains "claude";
//   - a directory component of the exe path is exactly "claude" (the install layout above).
func looksLikeClaude(exe string, argv []string) bool {
	if len(argv) > 0 && filepath.Base(argv[0]) == "claude" {
		return true
	}
	if exe == "" {
		return false
	}
	if strings.Contains(strings.ToLower(filepath.Base(exe)), "claude") {
		return true
	}
	for _, part := range strings.Split(filepath.Dir(exe), string(filepath.Separator)) {
		if part == "claude" {
			return true
		}
	}
	return false
}

// errUnsupported marks platforms without /proc (see proc_other.go).
var errUnsupported = errors.New("discover: no /proc on this platform")

// parseStatStart: see procStartTicks (proc_linux.go).
func parseStatStart(b []byte) (uint64, error) {
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, errors.New("bad stat")
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return 0, errors.New("short stat")
	}
	return strconv.ParseUint(f[19], 10, 64)
}
