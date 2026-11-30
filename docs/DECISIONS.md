# Decisions

| Decision | Why |
|---|---|
| Attribute operations by running one request at a time | Needs no change to the app. Where it is not certain, the answer is NOT CONTROLLED. |
| The app command is never in the scenario | Scenario files stay pure data. |
| Table-level footprints | Safe without a SQL parser. Costs some pruning. |
| Pruning is off unless a scenario says `shared_memory: false` | The proxies cannot see memory inside the app. |
| Sleep sets only, no persistent sets or preemption bound | Simple and checkable against full enumeration. A preemption bound combined with sleep sets would be unsound. |
| Lifetimes are stripped from Redis commands | Real time must not decide anything. |
| `BEGIN` is not scheduled | It has no effect another connection can see under READ COMMITTED. Above it, reads are treated as touching everything. |
| Stress goes through the pass-through proxies and gets the same faults | Same rules and the same chances, so the comparison is fair. The proxy adds a little latency to stress. |
| A fresh app process for every confirming and shrinking run | Reusing the process is only an option for the search, for apps without memory. |
| Replica lag is simulated with a table | A real replica would need control of WAL replay. Said plainly in the docs. |
| `search` and `appproc` tests run without the race detector in CI | Model enumeration is single-threaded and slow under it; the race detector needs more memory than the limit test allows. |
| The exhaustive search is seeded | So that 20 repetitions with different seeds mean something. |
| Evaluation budgets: 100 runs or 2 seconds, 20 seeds | Fits in free CI minutes. Written before the held-out apps ran. |
| PCT depth 3 | The default chosen before the development corpus was run. |
