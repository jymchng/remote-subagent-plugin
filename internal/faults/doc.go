// Package faults holds the fault-injection tests of PRD-20 P20-R3. They run real `rsap serve`
// processes, one HOME and RSAP_HOME per machine, with fake sessions (testdata/sink) that discovery
// takes for Claude Code, and inject faults into those processes: SIGKILL mid-burst, SIGSTOP, a full
// disk, a truncated spool, a corrupt frame on an authenticated link, an expired and a revoked
// certificate, and a receiver that does not read. Each test states the documented behaviour it
// checks; the common check is that no acknowledged message is lost and that a pair's messages
// arrive in order. Linux only (the sink reads /proc).
package faults
