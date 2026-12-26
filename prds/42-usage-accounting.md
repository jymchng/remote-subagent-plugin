# PRD-42: What sessions used: tokens and time per session, tree and machine

Status: scheduled (Wave 8). Builds on PRD-24 (turn watcher), PRD-27 and PRD-29 (trees).

## Summary

A prompt can start a tree of sessions on several machines, and nobody can say afterwards what it used. The transcripts hold it: every
assistant record of Claude Code has its token counts. This PRD adds them up where the session ran and shows them anywhere.

## Requirements

- P42-R1. **`rsap usage [<address>...]`** prints per session: model, turns, time spent in turns, input, output, cache-read and
  cache-write tokens. Without an address: every session RSAP started that this mesh still knows.
- P42-R2. **Sums.** `--tree <address>` adds up a spawn tree, `--by machine|model|group` groups, `--since <dur>` limits, `--json`.
- P42-R3. **Counted once.** A record that Claude Code writes several times for one message (same message and request ID) counts once.
- P42-R4. **Honest.** RSAP prints tokens, not money. A session whose transcript or agent gives no counts shows `-` and not 0, and the
  sum says how many sessions it leaves out. A machine that cannot be reached is named.
- P42-R5. **Cheap.** The owner reads a transcript on from where it last stopped and keeps the sums; asking twice reads only new records.
- P42-R6. **Models can ask.** `/usage` as a control prompt and an MCP tool `usage`.
- P42-R7. **A token budget.** `--max-tokens <n>` on a spawn: after the turn that passes it, the session is stopped and its parent told, by
  the policy code of PRD-26.

## Interfaces

CLI `rsap usage`; control `/usage`; MCP `usage`; spawn flag `--max-tokens`; RPC `Usage` between machines.

## Acceptance criteria

- On two daemons with a fake claude, the sums of a tree over both equal those computed from the transcripts by an independent script.
- A repeated record, a truncated last line and a transcript that was replaced give correct sums.

## Risks

- The transcript format is Claude Code's and may change; golden samples pin it, and an unknown record counts as "no counts" (R4).

## Open questions

- None.
