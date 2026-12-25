//go:build linux

package discover

import (
	"errors"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// watchMask is every change to a directory entry that can change what a session file says:
// created, written, renamed in or out, removed, or its metadata changed; plus the directory
// itself going away.
const watchMask = syscall.IN_CREATE | syscall.IN_CLOSE_WRITE | syscall.IN_MODIFY | syscall.IN_MOVED_TO |
	syscall.IN_MOVED_FROM | syscall.IN_DELETE | syscall.IN_ATTRIB | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF |
	syscall.IN_ONLYDIR

// inotifyWatcher reports the names that changed in one directory. Reads go through the
// runtime poller (os.NewFile on a non-blocking fd), so Close unblocks the reader.
type inotifyWatcher struct {
	f      *os.File
	notify chan struct{}
	done   chan struct{}
	dir    string
	is     os.FileInfo

	mu    sync.Mutex
	names map[string]bool
	full  bool // the queue overflowed or the directory went away: read the whole directory
	lost  bool // the watch is gone (directory removed or moved)
}

func newWatcher(dir string) (watcher, error) {
	// Before the watch is set: a directory that is replaced in between counts as replaced.
	is, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	if _, err := syscall.InotifyAddWatch(fd, dir, watchMask); err != nil {
		syscall.Close(fd)
		return nil, err
	}
	w := &inotifyWatcher{
		dir: dir, is: is,
		f:      os.NewFile(uintptr(fd), "inotify"),
		notify: make(chan struct{}, 1),
		done:   make(chan struct{}),
		names:  map[string]bool{},
	}
	go w.read()
	return w, nil
}

func (w *inotifyWatcher) read() {
	defer close(w.done)
	buf := make([]byte, 64<<10)
	for {
		n, err := w.f.Read(buf)
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				w.mu.Lock()
				w.full, w.lost = true, true
				w.mu.Unlock()
				w.wake()
			}
			return
		}
		w.mu.Lock()
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			nameLen := int(ev.Len)
			end := off + syscall.SizeofInotifyEvent + nameLen
			if end > n {
				break
			}
			switch {
			case ev.Mask&syscall.IN_Q_OVERFLOW != 0:
				w.full = true
			case ev.Mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF|syscall.IN_IGNORED) != 0:
				w.full, w.lost = true, true
			case nameLen > 0:
				name := buf[off+syscall.SizeofInotifyEvent : end]
				for i, c := range name { // the name is NUL-padded
					if c == 0 {
						name = name[:i]
						break
					}
				}
				w.names[string(name)] = true
			}
			off = end
		}
		w.mu.Unlock()
		w.wake()
	}
}

func (w *inotifyWatcher) wake() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *inotifyWatcher) C() <-chan struct{} { return w.notify }

func (w *inotifyWatcher) Take() (names []string, full, lost bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for n := range w.names {
		names = append(names, n)
	}
	clear(w.names)
	full, lost = w.full, w.lost
	w.full = false
	return names, full, lost
}

// Replaced finds what inotify does not tell: that a directory further up was renamed, so that the path leads to another
// directory now, or to none.
func (w *inotifyWatcher) Replaced() bool {
	is, err := os.Stat(w.dir)
	return err != nil || !os.SameFile(is, w.is)
}

func (w *inotifyWatcher) Close() {
	w.f.Close()
	<-w.done
}
