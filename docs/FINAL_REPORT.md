# Final report

## What works

- Redis (RESP2/RESP3) and Postgres (protocol 3) proxies that stop every operation of an unmodified app,
  with a documented subset and refusal of everything else.
- A scheduler that controls commands, statements, commits, key expiry, dropped connections, crashes
  and late replies, and follows row locks with `pg_blocking_pids`.
- Five consistency rules with written definitions and tests for legal and illegal histories.
- Random, PCT and bounded exhaustive search. Pruning is compared with full enumeration on over 100
  random programs.
- Replay that answers REPRODUCED or DIVERGED; shrinking with a checked 1-minimal claim.
- CLI with exit codes and JSON reports, a dashboard started by one command, and a GitHub Action.
- Measured: see [EVALUATION.md](EVALUATION.md).

## What failed or fell short

- The claim that stress testing often misses these bugs holds for 3 of 8 development apps and
  practically none of the 4 held-out ones. Two held-out bugs were too easy to tell strategies apart.
- Exhaustive search found fewer bugs than random search within the same budget.
- The real library could not be controlled with two reads at once.
- Attribution fails by design for parallel work inside a request, and for a mutex that covers two
  operations.

## Bugs found in the checker while building it

- Pruning treated a fault and the end of a request as independent (found by the pruning check).
- The exhaustive search could index past the end of a shorter run; Lua scripts could touch undeclared
  keys; the Redis lease could be lost in a long run; scenario SQL ran as an administrator;
  `ROLLBACK TO` was not scheduled (found by the first review, all fixed before the evaluation).
- A finished run could be read while a shrink changed it; `EXPIRE k 0` was accepted; some details were
  not redacted; a negative `-confirm` confirmed anything (found by the final review, all fixed; none
  of these paths is used by the corpus, and the evaluation was run before these fixes, on v0.1).
- A slow connection set-up looked like a request waiting inside the app (found on the corpus).
- A request that ended while its operation was paused could be taken as finished (found by CI).

## What was not tested

- Apps in other languages, other Redis or Postgres client libraries than go-redis and pgx.
- Networks with latency, larger scenarios, long searches.
- TLS, Redis Cluster, Sentinel, Postgres pipelines with several statements, COPY: all refused.
- Windows beyond development use. The evaluation ran on Linux.
- A real Postgres replica.

## Resume bullets

Every number is from `docs/EVALUATION_TABLES.md` or `eval/raw`.

- Built a Go model checker for cache consistency that intercepts an unmodified app's Redis and Postgres
  traffic through protocol proxies and controls the order of every operation, commit, key expiry,
  crash and dropped connection.
- Found all 12 seeded cache bugs (4 held out until evaluation) in 240 of 240 seeded repetitions within
  2 seconds each, with 0 false reports in 1,920 searches of fixed versions, over four strategies.
- Reproduced 3,465 of 3,465 replays of found schedules in fresh processes, and shrank 170 of 170
  sampled failures to verified 1-minimal schedules.
- Validated pruning against full enumeration on 100+ generated programs, which exposed a soundness bug;
  caught 6 of 6 injected faults in critical rules.
- Compared honestly with stress testing: it found 72% of repetitions on the development set and 98% on
  the held-out set under the same run budget, against 99% and 100% for random controlled search.
