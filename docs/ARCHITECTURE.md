# Architecture

```
 scenario file ──► checker ──► search ──► engine (one run) ──► rules ──► report / trace
                                            │ releases one event at a time
        HTTP requests ──► app under test ───┤
                                            ├── Redis proxy ──► Redis (private index)
                                            └── Postgres proxy ─► Postgres (private database)
```

## The one idea

Every request is a *lane*. The engine lets exactly one lane run. It then waits until that lane
shows its next operation at a proxy or answers. So the next operation to arrive belongs to that
lane, and no code in the app is needed to say so. When this reasoning does not hold, the run ends
as NOT CONTROLLED (`attribute` in `internal/engine/run.go`).

## Parts

| Part | File | Job |
|---|---|---|
| RESP parser | `internal/resp/resp.go` | RESP2 and RESP3, bounded lengths and depth |
| Postgres parser | `internal/pgwire/pgwire.go` | Protocol 3 messages, bounded |
| SQL classifier | `internal/sqlinfo/sqlinfo.go` | Kind of statement and tables touched; "everything" when unsure |
| Proxies | `internal/proxy/` | Turn traffic into operations and ask a Gate before and after each |
| Engine | `internal/engine/run.go` | Lanes, events, waiting, faults, history |
| Stress | `internal/engine/stress.go` | The baseline: same app and rules, no control |
| Store | `internal/store/store.go` | Private database, private Redis index, snapshots |
| App process | `internal/appproc/` | No shell, explicit environment, memory limit |
| Rules | `internal/rules/rules.go` | Pure functions over a history |
| Search, shrinking | `internal/search/` | Know nothing about Redis or Postgres |
| Checker | `internal/checker/checker.go` | Probe, search, confirm, shrink |
| Dashboard | `internal/server/`, `web/` | One job at a time, bundled apps only |

## What an operation is

- Redis: one command. A `MULTI ... EXEC` block is one operation at `EXEC`, because queued commands
  have no effect before it. A Lua script is one operation over its declared keys. Scripts whose
  calls could touch anything else are refused.
- Postgres: one unit up to Sync (or one simple Query) that executes a statement. `BEGIN`,
  `SAVEPOINT`, `RELEASE`, prepares and empty pings pass without stopping, because no other
  connection can see them. `COMMIT`, `ROLLBACK` and `ROLLBACK TO` stop.
- Connection set-up passes without stopping.

Supported Redis commands are listed in `redisCommands` (`internal/proxy/redis.go`). Supported SQL:
SELECT, INSERT, UPDATE, DELETE, WITH and transaction control, one statement at a time. Anything
else is refused with an error and the verdict is UNSUPPORTED.

## Events

| Event | Meaning |
|---|---|
| start | the request is sent |
| op | the operation runs and its reply is delivered |
| late, reply | the operation runs now, its reply is delivered later |
| expire | a key with a lifetime disappears; lifetimes are stripped from commands, so nothing expires on its own |
| drop_before, drop_after | the connection breaks before or after the operation |
| crash | the app is killed, its transactions end, it starts again |

Faults are limited by the scenario's budget.

## Waiting for locks

If a Postgres statement gets no answer, the engine asks `pg_blocking_pids`. If another lane's
backend blocks it, the lane is parked. After each later event the engine checks again, and the
reply becomes its own event. Deadlocks are resolved by Postgres and then continue.

If a request is silent and no connection is being opened, it counts as waiting inside the app
(a mutex, a singleflight). It is followed when attribution stays certain.

## Limits

- One operation in flight per request. Parallel work inside a request is NOT CONTROLLED.
- A mutex that covers two operations is NOT CONTROLLED when another request waits for it, because
  the second operation could come from either.
- Traffic while the app starts, and starts again after a crash, is not scheduled.
- Replica lag is simulated with a table and a copy job.
- Pruning is used only when a scenario says requests do not share memory inside the app, when the
  schema has no triggers, views, functions or foreign keys, and without bounded staleness.
