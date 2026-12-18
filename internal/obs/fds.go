package obs

import (
	"os"
	"runtime"
)

// OpenFDs counts the process's open file descriptors (/proc/self/fd on Linux, /dev/fd on
// macOS); -1 when neither can be read.
func OpenFDs() int {
	dir := "/proc/self/fd"
	if runtime.GOOS == "darwin" {
		dir = "/dev/fd"
	}
	f, err := os.Open(dir)
	if err != nil {
		return -1
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return -1
	}
	return len(names) - 1 // the directory handle itself
}
