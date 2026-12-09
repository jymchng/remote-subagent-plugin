# PRD-15: Resource inventory

## Summary

Each daemon measures its machine's CPU, RAM, disk and session load and gossips a compact
summary (PRD-05). The inventory feeds `--machine auto` placement (PRD-13), the SessionStart
machine table (PRD-14) and the spawn resource guard (PRD-11).

## Motivation

The model must choose machines "based on each machine's RAM and storage"
(REQUIREMENTS.md #8). With many machines it also needs load and a way to leave the choice
to the system.

## Requirements

- P15-R1. **Metrics collected:** logical CPUs, 1/5/15-minute load, CPU utilisation %, RAM
  total/available, swap used, disk total/free for the work directory filesystem, number of
  live sessions by status, `claude` installed and version, OS/arch, uptime, operator tags.
- P15-R2. **Source.** `/proc` on Linux, `sysctl`/`host_statistics` equivalents on Darwin,
  through the standard library and small syscalls (no cgo). No external binary is
  executed on the hot path.
- P15-R3. **Cadence.** Sampled every 2 s (cheap counters), summarised and gossiped every
  5 s **only if changed beyond a threshold** (RAM/disk > 2%, load > 0.25, session count
  changed), or every 30 s regardless.
- P15-R4. **Size.** The gossiped summary is ≤ 128 bytes (fixed-point integers).
  The detailed record is fetched on demand over the `RPC` stream
  (`rsap machines --detail`).
- P15-R5. **Never expensive.** Sampling uses < 0.1% of one core. It never calls
  `claude agents` (existing rule: `ping` must never call it, AGENTS.md).
- P15-R6. **Staleness.** Each record carries `sampled_at`. Placement ignores records older
  than 20 s and reports the machine as `stale`. The target machine re-checks the resource
  guard at spawn time (PRD-11), so staleness cannot overcommit.
- P15-R7. **Tags.** `rsap mesh tag add|rm <tag>` sets operator tags (`gpu`, `big-disk`,
  `fast-net`). Tags gossip with membership.
- P15-R8. **RTT** to every peer is measured by the SWIM probes (PRD-05) and exposed.
- P15-R9. **Human and model formats.** `rsap machines` prints a table. The hook adds a
  compact text version to context:
  `gpu1  up  ram 31/64G  disk 410G  load 0.4  sess 3  rtt 2ms  tags gpu`.
  **W1 correction:** that example is 68 characters, so "≤ 60 chars" could not hold. `Line()`
  budgets 68, and `LineN(60)` degrades by dropping tags, then rtt, then shortening the name.
- P15-R10. **Disk target** is the filesystem holding `~/rsap-work`. Overridable with
  `inventory.work_dir`.
- P15-R11. **Containers.** Honour cgroup v2 limits (`memory.max`, `cpu.max`) when present, so
  a containerised machine reports what it can actually use.

## Design

`inventory.Sampler` runs one goroutine with a ticker, writes into an `atomic.Pointer`, and
publishes change events to the mesh. `Placement` reads snapshots lock-free.

## Interfaces

Go: `inventory.Current() Record`, `inventory.Subscribe()`. CLI: `rsap machines [--json]
[--detail]`.

## Acceptance criteria

- Values match `free -b`, `df` and `uptime` within 2% on Linux (test with fixtures) and
  `vm_stat`/`df` on Darwin.
- In a container with a 2 GiB memory limit, total RAM reports 2 GiB.
- Unchanged machines send no inventory gossip for 30 s (verified by metric).
- Sampler overhead benchmark under 0.1% CPU.

## Risks

- Darwin has no `/proc`. Needs sysctl via `golang.org/x/sys/unix`, an acceptable dependency.
- Load is a poor proxy for what a Claude session will need. Placement weights are
  configurable and the reason is always shown.

## Open questions

- Add GPU info (nvidia-smi). Out of scope for v2, available through tags.
