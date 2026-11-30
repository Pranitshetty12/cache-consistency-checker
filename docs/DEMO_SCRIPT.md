# Two-minute demo

Before you start: `docker compose up --build -d --wait`, then open http://127.0.0.1:8700.

**0:00 The problem.** "This app reads a row, caches it, and deletes the cache key on writes. It has a
timing bug: a slow reader can put the old value back after the delete. It stays there."

**0:15 Stress testing.** Run:

```
docker compose exec app /app/ccc stress -scenario corpus/scenarios/stale_fill.yaml -reuse-app -runs 200 -- /app/corpusapp -app stale_fill -variant buggy
```

"200 rounds of the same four requests at full speed. Read out how many broke the rule." Say the
number that is printed, whatever it is.

**0:40 The checker.** In the dashboard start a check: app *Stale fill after invalidate*, version
*Buggy*, search *Random*, seed 1. "Same requests. Every Redis command and Postgres statement now waits
until the scheduler releases it."

**1:00 Shrinking.** "It found a schedule, replayed it five times in fresh processes, and shrank it.
1-minimal means that removing any one remaining request or switch makes the bug go away."

**1:15 The timeline.** Press First, then Next until the end. "The line is the path of control. The
reader has the old row. The writer updates and deletes. The reader then fills the cache: Redis says
old, Postgres says new."

**1:35 Replay.** Press *Replay shrunk*. "The same schedule on demand. If the app behaved differently
it would say Diverged."

**1:45 The fix.** Start the same check with version *Fixed*. "None found within this budget. It does
not say correct."
