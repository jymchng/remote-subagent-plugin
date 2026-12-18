// Package sim is the deterministic simulation of the mesh (PRD-20 P20-R2).
//
// One run is N nodes on a virtual clock, exchanging packets over a fake network whose faults (drop,
// delay, duplicate, reorder, partition) and process faults (crash and restart, SIGSTOP-like stall,
// full disk) all come from one seeded random source. Every node drives the REAL code where its API
// allows it:
//
//   - registry.Registry: owner writes (Put, Remove), replica frames (ReplaceMachineInc, which decides
//     alias races and tombstones), MarkMachine on link loss, Save/Load across a crash;
//   - spool.Spool: every acknowledged message is appended (fsynced) before it counts as accepted, the
//     sender reads it back with Pending and removes it with Ack, and a crash closes and reopens it;
//   - spool.Dedup: the receiver's two-phase duplicate filter (Begin before delivery, Done after);
//   - wire.RewriteFrom and wire.Parse: the receiver rewrites `from` and the stub receiver parses the
//     line it is given, so a corrupted line is caught.
//
// The delivery protocol (one message in flight per destination machine, retry with backoff, ack on
// "delivered") and SWIM membership (probe, indirect probe, suspicion scaled by log2 N, refutation by
// incarnation, anti-entropy) live inside internal/mesh behind real links and goroutines, so the
// simulation re-states their rules here, step for step with mesh/deliver.go and mesh/swim.go.
//
// After each run the checker verifies (check.go): registry replicas converge to each owner's view;
// no alias has two live holders; every acknowledged message is observed at least once, in per-pair
// order, and exactly once unless a crash hit between delivery and the dedup confirmation; membership
// converges within the PRD-05 bound. Each run hashes its event trace, so a failure is reported with
// its seed and replays bit-for-bit (sim_test.go checks both).
package sim
