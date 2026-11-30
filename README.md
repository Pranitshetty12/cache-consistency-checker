# Cache-Consistency Checker

Finds timing bugs that make an app show old data from its cache, shrinks each one to a few steps,
and replays it on demand.

![Stepping through a shrunk schedule: a slow reader puts an old value back after the writer deleted it](docs/img/timeline.gif)

The app connects through two proxies, one for Redis and one for Postgres. Every command and
statement stops there until the scheduler releases it, so the checker decides the order. The app
itself is not changed; only its connection addresses are.

## Results

12 small apps with one known cache bug each, 20 seeds, 100 runs per search. Method, tables and raw
data: [docs/EVALUATION.md](docs/EVALUATION.md).

| Strategy | Bug found, 8 development apps | Bug found, 4 held-out apps | False reports on fixed versions |
|---|---|---|---|
| Plain stress | 115 of 160 (72%) | 78 of 80 (98%) | 0 of 240 |
| Random | 158 of 160 (99%) | 80 of 80 (100%) | 0 of 240 |
| PCT | 156 of 160 (98%) | 80 of 80 (100%) | 0 of 240 |
| Exhaustive, pruned | 139 of 160 (87%) | 80 of 80 (100%) | 0 of 240 |

Replays in fresh processes: 3465 of 3465 reproduced. Shrinking: 13 to 7 events at the median on the
development apps.

**Limits.** The corpus is small and written by the author. Stress testing did well on many of these
apps: it always missed partial_multi_key and mostly delete_before_commit, but found most others and
almost everything in the held-out set. "None found" means none within the budget, never "correct".
One operation in flight per request; parallel work inside a request is reported as NOT CONTROLLED.
Only a documented subset of both protocols is accepted.

## Start

```
docker compose up --build -d --wait
```

Open http://127.0.0.1:8700. Stop with `docker compose down`.

![The run page in the dark theme](docs/img/run-dark.png)

## Command line

Needs Go and the two servers (`docker compose up -d --wait postgres redis`).

```
go build -o bin/ ./cmd/...
bin/ccc check  -scenario corpus/scenarios/stale_fill.yaml -out trace.json -- bin/corpusapp -app stale_fill -variant buggy
bin/ccc replay -trace trace.json -times 10 -- bin/corpusapp -app stale_fill -variant buggy
bin/ccc stress -scenario corpus/scenarios/stale_fill.yaml -reuse-app -- bin/corpusapp -app stale_fill -variant buggy
```

| Exit code | Meaning |
|---|---|
| 0 | none found within the budget, or reproduced |
| 1 | a rule was broken and replayed |
| 2 | bad usage |
| 3 | error, including a hang or crash of the app |
| 4 | not controlled, or unsupported traffic |
| 5 | diverged from the trace |
| 6 | broken once but did not replay |

To check your own app, write a scenario like those in `corpus/scenarios`. The app must read its
addresses from `REDIS_ADDR` or `REDIS_URL`, `DATABASE_URL`, and `LISTEN_ADDR` or `PORT`. A pull
request check is in [examples/pull-request.yml](examples/pull-request.yml).

## Documents

- [Architecture](docs/ARCHITECTURE.md), [consistency rules](docs/CONSISTENCY_RULES.md), [search, shrinking and replay](docs/SEARCH.md)
- [Threat model](docs/THREAT_MODEL.md), [decisions](docs/DECISIONS.md)
- [Evaluation](docs/EVALUATION.md), [final report](docs/FINAL_REPORT.md)
- [Two-minute demo](docs/DEMO_SCRIPT.md), [interview questions](docs/INTERVIEW.md)

## Tests

```
CCC_TEST_PG=127.0.0.1:55432 CCC_TEST_REDIS=127.0.0.1:56379 go test ./...
cd web && npm ci && npx playwright install chromium && npx playwright test   # with the app running
python scripts/mutate.py
```
