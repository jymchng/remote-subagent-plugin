# PRD-31: Placement v2: GPUs, capacity queueing and affinity

Status: proposed (2026-12-19). Extends PRD-13 (P13-R4/R5) and PRD-15.

## Summary

`--machine auto` scores machines by free RAM, free disk, load and session count, and filters by `--min-ram`,
`--min-disk`, `--tag` and `--exclude`. It cannot see GPUs (out of scope for v2, P15 open item), it fails at once
when nothing fits, and it knows nothing about where related work already is. This PRD adds GPU inventory,
labels with values, a spawn queue that waits for capacity, and affinity to sessions, repositories and machines.

## Motivation

- GPU work is a natural reason to send a session elsewhere; today it needs hand-set `gpu` tags that do not say
  how many GPUs are free.
- A batch of spawns (PRD-30) on a busy mesh fails part-way instead of waiting a minute for a slot.
- A follow-up session on the same repository should land where the PRD-25 object cache already holds it.

## Requirements

- P31-R1. **GPU inventory.** On Linux, when `nvidia-smi` exists, the sampler records GPU count, model, total and
  free memory and utilisation every 30 s (never on the 2 s hot path, P15-R5), and gossips a fixed-size summary.
  Flags `--gpus <n>` and `--min-vram 24g` filter on it. Missing tool = zero GPUs, no error.
- P31-R2. **Key-value labels.** `machine.labels` (`region=eu`, `arch=arm64`, `class=build`) next to the existing
  tags. `--label region=eu` filters; `--prefer region=eu` scores (not a filter). OS and architecture are automatic
  labels.
- P31-R3. **Queue instead of fail.** `--queue <dur>` (default 0, i.e. today's behaviour): when no machine fits, the
  spawn waits up to `dur` for one to fit (re-evaluated on every inventory or registry change), then fails with
  `no_machine_fits` as today. Queued spawns are served in arrival order per caller machine. The hook returns at
  once when the wait exceeds `--wait`, with a `queued` reply; the session is started later and reported through
  PRD-24 notifications.
- P31-R4. **Affinity.** `--near <addr>` prefers the machine of that session (for sibling work on the same files);
  `--repo` (PRD-25) prefers machines whose workspace cache holds the repository's root commit; `--avoid <addr>`
  spreads away from a session. Affinities add to the score; only `--machine`, filters and `--exclude` are hard.
- P31-R5. **Explainable choice.** The reply already says why a machine was chosen (P13-R4); it adds the runner-up
  and, for `no_machine_fits`, each machine's failing constraint in one line. `rsap place --dry-run <flags>`
  prints the ranking without spawning.
- P31-R6. **Reservations.** Between choosing a machine and its spawn starting, the chosen capacity (RAM estimate,
  GPU count) is reserved in the registry for up to 60 s so concurrent placements from several machines do not all
  pick the same free GPU.
- P31-R7. **Weights.** The score weights (P13-R4, now config keys `placement.weight_*`) are reloadable.

## Design

- The inventory record grows from at most 128 bytes (P15-R4) to 160 bytes when GPUs are present; machines without
  GPUs send the old size. The gossip codec carries a version byte already.
- The queue lives in the caller's daemon; its entries survive a daemon restart only as failures reported to the
  caller (a queued spawn is not durable).

## Interfaces

- Flags: `--gpus`, `--min-vram`, `--label`, `--prefer`, `--queue`, `--near`, `--avoid`. CLI: `rsap place --dry-run`.
- Config: `[machine] labels`, `[placement] weight_ram|weight_disk|weight_load|weight_sessions|weight_affinity`.
- `rsap machines --detail` shows GPUs and labels; SessionStart adds `gpu 2×A100 free 1` to a machine line only when
  present.

## Acceptance criteria

- With a fake `nvidia-smi` in `PATH` on one of three daemons, `--gpus 1` places on it; a second concurrent
  `--gpus 1` spawn with one GPU left queues (`--queue 2m`) until the first session stops.
- `--prefer region=eu` places on an EU-labelled machine when it has room and elsewhere when it is full.
- `rsap place --dry-run --min-ram 64g` on a mesh without such a machine names each machine's free RAM.

## Risks

- GPU sampling via `nvidia-smi` costs about 50 ms per call; the 30 s cadence keeps it negligible. Other vendors
  (ROCm) are left to labels.

## Open questions

- None.
