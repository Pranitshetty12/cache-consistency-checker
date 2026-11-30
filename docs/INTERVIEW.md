# 20 hard questions

**1. How do you know which request sent an operation, without changing the app?**
Only one request runs at a time, so the next arrival is its. `settle` and `attribute` in
`internal/engine/run.go`. When more than one request could have sent it, the run is NOT CONTROLLED.

**2. Why not inject a header or use a driver hook?**
The requirement was that only connection addresses change. The price is the limit in question 1.

**3. What if a request blocks on a row lock held by another request?**
`await` polls `pg_blocking_pids` for that backend. If another lane blocks it, the lane is parked and
its reply later becomes its own event. Time is not used to decide this.

**4. One commit can let a waiting autocommit statement commit at once. Do you miss a version?**
`prepareCommit` reads the objects inside the committing transaction first (`Op.Probe`). Two or more
such statements, or a higher isolation level, give NOT CONTROLLED. Test:
`TestRowLockIsFollowedAndEveryVersionSeen`.

**5. How does key expiry become deterministic?**
The proxy removes lifetimes (`set` in `internal/proxy/redis.go`) and remembers the key. Expiry is an
event the scheduler may choose. Scripts that set a lifetime are followed by PTTL and PERSIST.

**6. A Lua script can touch any key. How is its footprint sound?**
`checkScript` in `internal/proxy/lua.go` accepts only calls with a literal command and keys from
KEYS. EVALSHA runs only for scripts that passed. This came from a review finding.

**7. Why sleep sets and not full DPOR?**
They are small enough to verify against full enumeration, and they need only a dependence relation.
They still start redundant runs that are cut short. Persistent sets would avoid some of those.

**8. How do you know pruning loses nothing?**
Not proven. `TestPruningFindsExactlyTheSameViolations` compares with full enumeration on over 100
random programs, and a second test shows the check fails with wrong footprints. It caught a real
bug: a fault and the end of a request do not commute, because the run ends with the last request.

**9. Why does the dependence relation include request starts and ends?**
Read-your-writes and monotonic reads depend on real-time order between requests. Two schedules that
differ only there can differ in their verdict.

**10. Is PCT's probability guarantee valid here?**
Not claimed. The number of events is estimated from earlier runs and faults were added.

**11. What exactly does 1-minimal mean?**
Every single request and departure was removed on its own and the bug went away. `shrinker.spare`
withdraws the claim if a removal kept the bug without giving something simpler. Checked
independently by `TestShrinkIsOneMinimal`.

**12. When is a replay a success?**
Same events, same operation text, same replies, same rule broken. Anything else is DIVERGED
(`ReplayOnce` in `internal/checker/checker.go`). A test edits one reply and expects DIVERGED.

**13. How can a "none found" be wrong?**
Budget too small, a rule or object not declared, behaviour at start-up (not scheduled), or a wrong
`shared_memory: false`. That is why the message says "within this budget".

**14. Can the checker report a false violation?**
A wrong scenario can, for example a wrong object query. Values must be unique per object so that
reads match versions, and the loader enforces it. The evaluation counts reports on fixed versions.

**15. Is the stress comparison fair?**
Same app, requests, rules and fault budget, and it gets equal runs and equal time. It runs through
pass-through proxies, whose cost is measured. It has no delays or noise injection, which would help it.

**16. Why are the bugs author-made, and what does that mean?**
They are the known cache patterns. Twelve of them cannot support a general claim, and the report says so.
Four were held out and not run before the evaluation.

**17. How is another program's data protected?**
A new Postgres database and role per check, and the proxy refuses any other name. A Redis index is
taken only if it is empty or marked, by one script that checks and sets a lease.

**18. What happens if the app deadlocks or dies?**
A hang or an exit is ERROR, never a pass, and an available fault must not hide a hang
(`onlyFaults` in `loop`). Test: `TestHangExitAndUnsupported`.

**19. How do you detect randomness?**
The plainest schedule runs twice in fresh processes and the operations and replies are compared
(`probe`). Randomness that only shows on other paths appears later as DIVERGED or UNCONFIRMED.

**20. What would you do next?**
Row-level footprints, an optional request id in SQL comments for parallel work inside a request, and
a real replica. None of these is built.
