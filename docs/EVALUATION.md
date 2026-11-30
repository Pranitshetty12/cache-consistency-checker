# Evaluation

All tables: [EVALUATION_TABLES.md](EVALUATION_TABLES.md). Raw records: `eval/raw/`. Regenerate every
table with `bash scripts/tables.sh`; CI fails if the result differs from the committed file.

## Claim under test

For a supported app and a declared rule, the checker finds seeded cache bugs that normal stress
testing often misses, replays each one reliably, and reports nothing on the fixed version within the
same budget.

## Method

- 12 small apps written before the search existed, each buggy and fixed. 8 for development, 4 held
  out. The held-out apps were first run by the evaluation itself, on the same commit as the
  development run. No search parameter was changed after the first development run.
- Strategies: stress (every request at once, no control), random, PCT (depth 3), bounded exhaustive
  with pruning. Same app process handling, same requests, same rules, same fault budget for all.
- Two budgets: 100 runs, and 2 seconds. 20 repetitions with seeds 1 to 20. Search stops at the first
  violation.
- Every finding under the run budget is replayed 5 times in fresh processes. Repetitions 1 to 5 are
  also shrunk and the result replayed.
- GitHub-hosted runners, 2 CPUs, 8 GB. CPU models differ between shards and are listed in the tables,
  so absolute times are noisy. Commit, versions and seeds are in the raw records.

## Results

| | Development, 8 apps | Held out, 4 apps |
|---|---|---|
| Bug found, 100 runs: stress | 115 of 160 repetitions | 78 of 80 |
| random | 158 of 160 | 80 of 80 |
| PCT | 156 of 160 | 80 of 80 |
| exhaustive | 139 of 160 | 80 of 80 |
| Bug found, 2 seconds: stress | 138 of 160 | 80 of 80 |
| random | 160 of 160 | 80 of 80 |
| PCT | 160 of 160 | 80 of 80 |
| exhaustive | 152 of 160 | 80 of 80 |
| False reports on fixed versions, all strategies, both budgets | 0 of 1280 | 0 of 640 |
| Replays that reproduced | 2265 of 2265 | 1200 of 1200 |
| Events before and after shrinking (medians over strategies) | 13 to 7 | 9 to 10, then 6.5 |
| Shrunk results shown to be 1-minimal, and replayed | 110 of 110 | 60 of 60 |

## What the results say about the claim

- **Replays and fixed versions: supported** on this corpus.
- **Found by the checker: supported.** Random and PCT found every bug in every repetition within 2
  seconds.
- **"Often missed by stress": only partly.** Under the run budget, stress missed partial_multi_key
  in all 20 repetitions and delete_before_commit in 17, and expired_lock in 8. On the other five
  development apps it found the bug every time. On the held-out apps stress did almost as well as the
  checker: 78 of 80. Two held-out bugs (replica_lag, rollback_write) are shallow: stress found them
  in its first run at the median, so they do not separate the strategies at all.
- Stress is faster per run: about 300 runs per second against about 190. On a fast server with local
  databases plain concurrency already produces many interleavings. Over a network, or on the Windows
  machine where development happened (0 of 200 on stale_fill), it does worse; that was not measured
  systematically.
- **Exhaustive** search is worse than random at finding bugs quickly. It stays in one part of the tree. Its use
  is covering small scenarios completely.

## Costs

One operation through a pass-through proxy took about 23 to 56 microseconds more at the median (Redis
GET 66 to 89, and 98 to 144 on another machine; Postgres SELECT 100 to 129, and 165 to 221). Peak memory
of the checker process was 22 to 24 MB. App processes are not included.

## Mutation check

6 of 6 mutations were caught by the test written for the broken rule (`eval/raw/mutation.txt`,
`scripts/mutate.py`).

## Real library

`github.com/go-redis/cache/v9` v9.0.0, unmodified, used as its README shows.

- Two reads at once: NOT CONTROLLED. The library lets one wait for the other in memory, and the next
  operation could then come from either (`eval/raw/library_concurrent_readers.txt`).
- One read against one write: the stale fill was found in run 15, replayed 5 of 5, shrunk to 7 events
  (`eval/raw/library.txt`). This is a known property of cache-aside with delete-on-write. It is not a
  defect claim about the library, and it was not reported to anyone. The entry also has a lifetime, so
  it would disappear after an hour.

## Limits of this evaluation

- The corpus is small and written by the author of the checker, with one known bug per app, 2 to 4
  requests and a handful of operations. It cannot show how the checker does on real applications.
- The bug patterns of development and held-out apps are related; several share the same fix.
- The intervals in the tables treat repetitions as independent. They describe these 12 apps, not
  cache bugs in general.
- "Held out" means not run or tuned on. The author knew the apps, because the same author wrote them.
- Replica lag is simulated with a table.
- Not measured: networks with latency, larger scenarios, apps in other languages, memory of the app.
