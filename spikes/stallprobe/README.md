# Host stall probe (Wave 1)

Two small C programs, no Go runtime, to separate "our code is slow" from "this host stalls".

    gcc -O2 -o stall stall.c && ./stall 10
    gcc -O2 -o pingpong pingpong.c -lpthread && ./pingpong 20000

- `stall` spins on `CLOCK_MONOTONIC` and reports every gap over 1 ms. A thread that never blocks.
- `pingpong` bounces 4 bytes over a unix `socketpair` between two threads (blocking read, wake,
  write), which is what a hook or peer-socket round trip does at the kernel level.

Measured 2026-12-08 on the shared 8-vCPU test host at load average 54 to 56
(`uptime`; unrelated processes). `stall`: 0 gaps in 10 s, plain and with `chrt -f 50 taskset -c 2`.
`pingpong`, 20,000 round trips each:

| Run | p50 | p99 | p99.9 | max | round trips over 50 ms |
|---|---|---|---|---|---|
| plain 1-4 | 15 to 24 us | 34 to 44 us | 0.1 to 0.7 ms | 72 to 171 ms | 10 to 15 (0.05 to 0.08%) |
| `chrt -f 50 taskset -c 2,3` 1-4 | 37 to 41 us | 73 to 76 us | 70 to 71 ms | 73 ms | 26 to 29 (0.13 to 0.15%) |

Reading: a thread that blocks and is woken sometimes waits about 70 ms, in roughly 1 round trip
in 1,000, whatever the priority, and elevated priority and pinning did not remove it (they made
it slightly more frequent here). That is the same 67 to 97 ms p99.9 seen in every RSAP latency run.
So a p99.9 under a few ms cannot be demonstrated on this host by any implementation, and a p99
target is met only while fewer than 1% of samples hit a stall (about 10 of 1,000).
