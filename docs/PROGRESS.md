# Progress

## Done
- M1: protocol parsers, SQL classifier, both proxies, Compose services, CI. Merged to main.
- M2 gate passed locally and in CI: random search found stale_fill in run 11, replayed 100 of 100,
  fixed version none found in 200 runs, plain stress 0 of 200 (local Windows numbers). Merged (PR 1).
- M3 (branch m4-shrink, PR 2): rules, expiry, crash, dropped connection, late reply, NOT CONTROLLED
  tests. All pass locally.
- M4 code (PR 2): random, PCT, sleep-set exhaustive search, shrinking, traces, report, checker, CLI.
  Model-based property tests found and fixed one pruning bug (a fault and a request end do not
  commute).
- M7 code written early: internal/eval (harness and tables, unit tested), not wired into cmd/ccc.

## Next, in order
1. negative_caching buggy gives exit 4 (NOT_CONTROLLED), and delayed_double_delete was not seen yet. Cause of the first:
   see "Open problems".
2. Check PR 2 CI, fix, merge. M4 review: the read-only reviewer was started and stopped when the
   usage limit was reached, so it produced nothing. Run it again.
3. scripts/demo (vertical demo), tag v0.1 when CI is green on that commit.
4. M5: exhaustive is seeded and done; rerun the development corpus with pct and exhaustive.
   CI needs a corpus job. Tests for internal/search must be rerun after the seeded exhaustive change.
5. M6: internal/server + `ccc serve`, web/ (React, TypeScript, Tailwind, Playwright), Compose app
   service, GitHub Action example.
6. M7: wire `ccc eval` and `ccc tables`, sharded workflow on manual trigger, held-out apps
   (rollback_write, replica_lag, refresh_ahead, out_of_order_events: never run so far),
   go-redis/cache v9 app, mutation check (6 rules).
7. M8: final review, docs, FINAL_REPORT, tag v1.0.

## Design notes for the next session
- A request is a lane; only one lane runs at a time, so the next arrival belongs to it.
- Pass-through units (BEGIN, prepare, MULTI, queued commands) are not scheduled.
- Chooser(enabled, prev step). Event.Key has no text, Event.ID has. Traces store redacted IDs.
- search tests and appproc tests run without -race in CI (too slow / memory limit).
- Dashboard API plan: GET scenarios, runs, runs/{id}, trace; POST runs, cancel, replay, shrink;
  DELETE run; loopback only, Host check, X-CCC header on changes, one job at a time.

## Commands
```
docker compose up -d postgres redis
CCC_TEST_PG=127.0.0.1:55432 CCC_TEST_REDIS=127.0.0.1:56379 go test ./...
go build -o bin/ ./cmd/...
./bin/ccc check -scenario corpus/scenarios/stale_fill.yaml -reuse-app -out out/t.json -- bin/corpusapp -app stale_fill -variant buggy
./bin/ccc replay -trace out/t.json -times 3 -- bin/corpusapp -app stale_fill -variant buggy
```
Machine notes: the hook asks for facts before each new file (state them, then retry). Bash commands
over 8 KB fail. Only the containers ccc-postgres-1 and ccc-redis-1 belong to this project.

## Open problems
- negative_caching buggy ends NOT_CONTROLLED after 1 run with random search. Not diagnosed. Read
  the detail with: ./bin/ccc check -scenario corpus/scenarios/negative_caching.yaml -reuse-app -- bin/corpusapp -app negative_caching -variant buggy
- A mutex in the app that covers two operations is NOT CONTROLLED by design (attribution would be
  a guess). Document in M8.
