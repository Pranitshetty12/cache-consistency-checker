# Progress

## Done
- M1: protocol parsers, SQL classifier, both proxies, Compose services, CI.

## Next
- M2: scheduler and the stale-fill gate.

## Commands
```
docker compose up -d postgres redis
CCC_TEST_PG=127.0.0.1:55432 CCC_TEST_REDIS=127.0.0.1:56379 go test ./...
```

## Open problems
None.
