# Plan

## Core idea
One scheduler owns time. Every app request is a *lane*. The scheduler releases one lane at a
time, waits until that lane shows its next database operation or finishes, then chooses again.
Because only one lane ever runs, the next operation to arrive at a proxy belongs to it. That is
how operations are attributed to requests without changing the app.

## Packages
| Package | Job |
|---|---|
| `internal/resp`, `internal/pgwire` | Parsers for the supported protocol subset |
| `internal/sqlinfo` | Classify one SQL statement and the tables it touches |
| `internal/proxy` | The two proxies. They ask a Gate before each operation |
| `internal/scenario` | Scenario file format and limits |
| `internal/engine` | Scheduler, lanes, events, one controlled run |
| `internal/appproc` | App process with timeout, memory limit, explicit environment |
| `internal/store` | Checker-created Postgres database and Redis index |
| `internal/rules` | Consistency rules over histories |
| `internal/search`, `internal/shrink`, `internal/trace` | Search, shrinking, replay |
| `internal/server`, `web/` | Dashboard API and UI |
| `corpus/` | 12 apps, buggy and fixed, plus scenarios |
| `internal/eval` | Evaluation harness |

## Order
M1 proxies and CI, M2 gate, M3 rules and faults, M4 random/PCT/shrink/replay (v0.1), M5
exhaustive and development corpus, M6 dashboard and Action, M7 evaluation, M8 docs (v1.0).
