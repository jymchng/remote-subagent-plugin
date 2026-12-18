//go:build !linux

package discover

// No inotify: the scanner reads the whole directory on every tick (polling fallback).
func newWatcher(dir string) (watcher, error) { return nil, errUnsupported }
