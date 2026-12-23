package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// An OpenCode that its user started listens only with --port, --hostname or `server.port` in its settings (or as `opencode
// serve`), and says nowhere that it does. So its process is looked up.

type listener struct{ pid, port int }

// List finds the sessions that were used since the user's OpenCode started. OpenCode does not tell which one its terminal shows,
// and keeps all sessions of a project in one place, whatever process they ran in.
func (o *OpenCode) List(ctx context.Context) (out []Found, err error) {
	type server struct {
		openServer
		start time.Time
	}
	var all []server
	for _, l := range listeners(ctx) {
		env := environ(ctx, l.pid)
		if getenv(env, CallerEnv) != "" {
			continue // the server of RSAP, or something that one of its sessions runs
		}
		v := server{openServer: openServer{PID: l.pid, Began: began(l.pid), URL: "http://127.0.0.1:" + strconv.Itoa(l.port),
			User: getenv(env, "OPENCODE_SERVER_USERNAME"), Password: getenv(env, "OPENCODE_SERVER_PASSWORD")}}
		var perr error
		if v.start, perr = time.Parse("Mon Jan 2 15:04:05 2006", v.Began); perr == nil {
			all = append(all, v)
		}
	}
	slices.SortFunc(all, func(a, b server) int { return a.start.Compare(b.start) })
	at := map[string]int{}
	for _, v := range all {
		fs, lerr := v.sessions(ctx, v.start)
		if lerr != nil {
			if errors.Is(lerr, context.DeadlineExceeded) || errors.Is(lerr, context.Canceled) {
				err = lerr // busy, not gone
			}
			continue
		}
		for _, f := range fs {
			i, seen := at[f.ID]
			switch {
			case !seen:
				at[f.ID] = len(out)
				out = append(out, f.Found)
			case f.Busy || !out[i].Busy && !f.created.Before(v.start): // two terminals in one project: it began in the later one
				out[i] = f.Found
			}
		}
	}
	return out, err
}

type openFound struct {
	Found
	created time.Time
}

func (sv openServer) sessions(ctx context.Context, since time.Time) (out []openFound, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var p struct {
		Directory string `json:"directory"`
	}
	if err := sv.call(ctx, "GET", "/path", "", nil, &p); err != nil {
		return nil, err
	}
	var l []struct {
		ID        string `json:"id"`
		Parent    string `json:"parentID"`
		Directory string `json:"directory"`
		Title     string `json:"title"`
		Time      struct {
			Created int64 `json:"created"`
			Updated int64 `json:"updated"`
		} `json:"time"`
	}
	if err := sv.call(ctx, "GET", "/session", p.Directory, nil, &l); err != nil {
		return nil, err
	}
	busy := map[string]struct {
		Type string `json:"type"`
	}{}
	if err := sv.call(ctx, "GET", "/session/status", p.Directory, nil, &busy); err != nil {
		return nil, err
	}
	for _, x := range l {
		if x.ID == "" || x.Parent != "" || time.UnixMilli(x.Time.Updated).Before(since) {
			continue
		}
		b, ok := busy[x.ID]
		out = append(out, openFound{Found{Session{Agent: "opencode", ID: x.ID, Cwd: x.Directory, Name: x.Title, PID: sv.PID, Began: sv.Began,
			Addr: sv.URL, login: [2]string{sv.User, sv.Password}}, ok && b.Type != "idle"}, time.UnixMilli(x.Time.Created)})
	}
	return out, nil
}

// listeners are the processes of this user called opencode that listen on the loopback address or on all.
func listeners(ctx context.Context) []listener {
	if runtime.GOOS == "linux" {
		return procListeners()
	}
	out, _ := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-u", strconv.Itoa(os.Getuid()), "-c", "opencode", "-iTCP", "-sTCP:LISTEN", "-Fpn").Output()
	return lsofListeners(out)
}

func lsofListeners(out []byte) (ls []listener) {
	pid := 0
	for _, l := range strings.Fields(string(out)) {
		if v, ok := strings.CutPrefix(l, "p"); ok {
			pid, _ = strconv.Atoi(v)
			continue
		}
		for _, host := range []string{"n127.0.0.1:", "n*:"} {
			if v, ok := strings.CutPrefix(l, host); ok && pid > 0 {
				if port, err := strconv.Atoi(v); err == nil && !slices.Contains(ls, listener{pid, port}) {
					ls = append(ls, listener{pid, port})
				}
			}
		}
	}
	return ls
}

func procListeners() (ls []listener) {
	var pids []int
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		fi, err := os.Stat(d)
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
			continue
		}
		if b, _ := os.ReadFile(d + "/comm"); strings.TrimSpace(string(b)) == "opencode" {
			pid, _ := strconv.Atoi(filepath.Base(d))
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		return nil
	}
	b, _ := os.ReadFile("/proc/net/tcp")
	ports := map[string]int{} // by what a descriptor of the socket links to
	for sc := bufio.NewScanner(bytes.NewReader(b)); sc.Scan(); {
		f := strings.Fields(sc.Text()) // sl local remote state queues timer retransmits uid timeout inode
		if len(f) < 10 || f[3] != "0A" {
			continue
		}
		host, port, _ := strings.Cut(f[1], ":")
		if n, err := strconv.ParseInt(port, 16, 32); err == nil && (host == "0100007F" || host == "00000000") {
			ports["socket:["+f[9]+"]"] = int(n)
		}
	}
	for _, pid := range pids {
		fds, _ := filepath.Glob("/proc/" + strconv.Itoa(pid) + "/fd/*")
		for _, fd := range fds {
			to, _ := os.Readlink(fd)
			if n := ports[to]; n != 0 && !slices.Contains(ls, listener{pid, n}) {
				ls = append(ls, listener{pid, n})
			}
		}
	}
	return ls
}

// environ is the environment of a process of this user.
func environ(ctx context.Context, pid int) []string {
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
		return strings.Split(string(b), "\x00")
	}
	out, _ := exec.CommandContext(ctx, "ps", "eww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return strings.Fields(string(out))
}
