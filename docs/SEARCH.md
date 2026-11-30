# Search, shrinking and replay

## Random

At each point pick an ordinary event uniformly, or a fault one time in eight when one is possible.
The generator is PCG seeded with (seed, run number), so a run depends on nothing else.

## PCT

Probabilistic concurrency testing (Burckhardt, Kothari, Musuvathi, Nagarakatte, ASPLOS 2010).
Requests get random priorities and the highest one runs. At d-1 random points the running request
drops to the lowest priority. Faults fire at random points. The paper's probability bound is not
claimed here, because the number of events is estimated and faults were added.

## Bounded exhaustive

Depth-first search by running the app again from the start for every schedule. The seed only
changes the order in which branches are tried. It is bounded by runs and time. `exhausted` is
reported only when nothing is left.

**Pruning** uses sleep sets (Godefroid 1996). After event a was explored at a point, a sleeps in
the subtrees of its siblings until an event that depends on a runs. Two events depend on each other
(`Dependent` in `internal/engine/engine.go`) if any of these holds:

- same request, or either is marked global (crash, dropped connection, or no pruning allowed),
- both are faults, or one is a fault and the other ends a request (the run ends with the last one),
- one starts a request and the other ends one; or one starts or ends a request and the other
  changes a committed value, because the rules look at that order,
- they touch the same Redis key or Postgres table and at least one writes.

Tables are compared, not rows, and unknown SQL touches everything. This costs time, never bugs.

**Pruning check.** `TestPruningFindsExactlyTheSameViolations` builds over 100 random small
programs, enumerates all schedules, and compares the violations and the number of schedule classes
with the pruned search. It found a real bug during development: a fault and a request's end were
treated as independent. `TestPruningCheckNoticesWrongFootprints` shows the check can fail.

If repeating the same choices leads to different choices, the search stops as NOT CONTROLLED.

## Before the search

The plainest schedule runs twice in fresh processes, once slowly. Different operations or replies
mean random values or time decide what the app does: NOT CONTROLLED. This cannot detect everything.

## Confirming

A finding must replay in fresh app processes (5 times by default). Otherwise it is UNCONFIRMED.

## Replay

A trace lists every event with the operation's text, and every reply. Replay follows it. If an
event is not possible, a reply differs, the trace ends early, or the rule does not break, the
answer is DIVERGED. It is never a pass or a fail.

## Shrinking

A schedule is written as the default policy (finish the current request, then the next) plus a list
of departures from it. Shrinking tries to drop each request, then groups of departures, then single
ones, and accepts a candidate only if it has fewer requests or fewer departures and the same rule
breaks on the same object. It repeats until a full round changes nothing.

"1-minimal" means: every single remaining request and departure was removed on its own, and each
time the bug was gone. It does not mean that no smaller schedule exists. If the budget ended first,
or a removal kept the bug without being simpler, the report does not say 1-minimal.

## Numbers in reports

- *Distinct*: classes of schedules that differ in the order of two dependent events.
- *Conflict orders*: facts of the form "this conflicting operation ran before that one".
- *Pruned*: runs that were cut because an equivalent one had been run. They cost budget too.
