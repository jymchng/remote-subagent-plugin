//go:build linux

package discover

import (
	"bufio"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// The test binary doubles as a helper process: with RSD_HELPER_DIR set it listens on
// RSD_HELPER_N unix sockets in that directory, accepts and closes connections, and exits
// when its stdin closes. Benchmarks use it so the listeners' CPU use does not count
// against the scanner.
func TestMain(m *testing.M) {
	if dir := os.Getenv("RSD_HELPER_DIR"); dir != "" {
		n, _ := strconv.Atoi(os.Getenv("RSD_HELPER_N"))
		for i := 0; i < n; i++ {
			l, err := net.Listen("unix", filepath.Join(dir, "h"+strconv.Itoa(i)+".sock"))
			if err != nil {
				os.Exit(2)
			}
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					c.Close()
				}
			}()
		}
		os.Stdout.WriteString("ready\n")
		bufio.NewReader(os.Stdin).ReadByte() // blocks until the parent exits or closes
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startHelper returns the paths of n sockets served by a separate process.
func startHelper(tb testing.TB, dir string, n int) []string {
	tb.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "RSD_HELPER_DIR="+dir, "RSD_HELPER_N="+strconv.Itoa(n))
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { in.Close(); cmd.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		tb.Fatal("helper did not start")
	}
	var socks []string
	for i := 0; i < n; i++ {
		socks = append(socks, filepath.Join(dir, "h"+strconv.Itoa(i)+".sock"))
	}
	return socks
}
