//go:build !linux

package main

// Sessions are Linux threads (host.go); elsewhere newSession fails at threadStart, which reads
// /proc. The rest of the load test builds everywhere.
func gettid() int { return 0 }
