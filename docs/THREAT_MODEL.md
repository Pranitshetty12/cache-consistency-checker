# Threat model

The checker runs on a developer machine or in CI, next to an app its user trusts enough to run.

| Risk | What is done | What is left |
|---|---|---|
| A scenario or trace runs commands | Files are data. The app command comes only from the command line. Unknown fields are errors. Sizes are limited. | - |
| Scenario SQL attacks the server | It runs in a database the checker created, as a role that owns only that database and is not a superuser, so COPY PROGRAM and extensions are refused. | Scenario SQL can use CPU and disk of that Postgres. Use the bundled one. |
| Someone else's data is touched | A fresh Postgres database per check; the proxy refuses any other name. A Redis index is used only if it is empty or carries the checker's marker, under a lease checked in the same script that clears it. | - |
| Scripts reach other Redis data | Only Lua scripts whose calls name a listed command and take keys from KEYS are accepted. | - |
| The app misbehaves | Timeout per run, memory limit (RLIMIT_DATA or a job object), only its own environment variables, killed with the checker. | It is not a sandbox. The app can use the network and files of its user. In Compose it runs as an unprivileged user on a read-only file system without capabilities. |
| Unsupported traffic is forwarded | Refused with an error, the run becomes UNSUPPORTED. Unit tests check that nothing reaches the server. | - |
| Malformed traffic | Strict, bounded parsers with property and fuzz tests. | - |
| A web page attacks the dashboard | Loopback only; Host check against DNS rebinding; Origin check; a header that forms cannot send; CSP; no CORS. Only bundled apps can be started. | No login. Any user of the same machine can open it. |
| Secrets in reports | The generated database password is removed from messages; values that look like passwords or tokens are redacted in traces. | Redaction is a pattern, not a guarantee. Do not put real secrets in scenarios. |
| Secrets in the repository | gitleaks runs before pushes and in CI. The password in compose.yaml is for a throwaway local database. | - |

In Compose the dashboard listens on all addresses inside its container because Docker needs that
to publish a port. The port is published on 127.0.0.1 only, and CI checks this.
