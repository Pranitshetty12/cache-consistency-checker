# Consistency rules

The code is in `internal/rules/rules.go`. Legal and illegal histories for every rule are in
`internal/rules/rules_test.go`.

## Terms

- **Event**: one scheduling choice (a request starts, an operation runs, a key expires, ...).
  Events are numbered from 1. Event numbers are the only clock. Wall-clock time is never used.
- **Object**: a logical value. It has one SQL query for its committed value and one Redis key.
- **Version**: a value that was the committed value of an object, with the event at which it
  became so. The seed value is version 0 at event 0. After every event that may commit, the
  checker reads all objects with its own connection. If a commit also releases a statement that
  commits by itself in the same instant, the checker reads the first value inside the committing
  transaction, so no version is missed. If that is not possible the run is NOT CONTROLLED.
- **Read**: a request declared to observe an object. It has a start event (the request was sent)
  and an end event (the response arrived). Status 2xx gives a value, 404 means "no row". Any
  other status is not a read and adds a note.
- **Write**: a request declared to set an object. It is acknowledged if it answered 2xx.
- A read and a write **overlap** unless one ended strictly before the other started.
- Each write to an object in one scenario must use a different value, so a value names a version.

## Converges

After all requests have finished, for every object: the Redis key is absent, or its decoded value
equals the committed Postgres value. "No row" equals "no row".

It says nothing about values seen on the way.

## Read your writes

Let client c have an acknowledged write W of object x that ended before c's read R of x started.
Then R must not return a version older than the version W made.

A write that is not acknowledged, that overlaps R, or that belongs to another client gives no
obligation. A value that was never committed is the business of the valid-values rule.

## Monotonic reads

Let client c have reads R1 and R2 of object x, where R1 ended before R2 started. Then R2 must not
return an older version than R1. If a value occurs twice in the version list, the reading that
makes the history legal is used.

## Valid values

Every read must return a value that was committed at or before the read's end event. This catches
three things, and the report says which: a value no request wrote, a value whose transaction never
committed, and a value that was visible before its commit (a dirty read through the cache).

Old values are allowed by this rule.

## Bounded staleness, limit k

Let R return a version that was replaced at event s. Then R must have started at event s + k or
earlier. A version replaced while R was running is always allowed. Because every event counts, a
scenario with this rule runs without pruning.

## Stress runs

Stress runs do not stop at commits, so a version that is replaced at once may be missed. A read of
a value that some request wrote, but that is not a known version, is then skipped, not reported.
This can only make stress find less of the valid-values rule, never report a false violation.
