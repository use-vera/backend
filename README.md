# Vera backend v2

The Go and Postgres backend for Vera. It replaces the Node.js and MongoDB
backend on the `main` branch of this repository. The full plan is in the app
repository at `strategy/backend-v2-plan.md`.

Status: milestone 0, the foundation and security base. No feature endpoints yet.

## Run it locally

You need Go and Docker.

```bash
cp .env.example .env
```

```bash
make keys >> .env
```

```bash
make up
```

```bash
make migrate
```

```bash
make run
```

The API listens on `http://localhost:8080`. `GET /health` says the process is
up; `GET /ready` says it can reach Postgres and Redis.

Local Postgres is on port 5544 and Redis on 6380, so they don't clash with
other projects.

## Commands

| Command | What it does |
| --- | --- |
| `make up` / `make down` | Start or stop local Postgres (with PostGIS) and Redis |
| `make keys` | Print a fresh set of secrets for one environment |
| `make migrate` | Apply database migrations |
| `make run` / `make worker` | Run the API or the background worker |
| `make test` | Unit tests, with the race detector |
| `make test-integration` | Tests that need the local database |
| `make check` | Format, vet and unit tests: what CI runs first |

## Layout

| Path | Purpose |
| --- | --- |
| `cmd/api`, `cmd/worker`, `cmd/keygen` | The three programs |
| `api/openapi.yaml` | The API contract, written before the code |
| `db/migrations` | SQL migrations (goose) |
| `internal/config` | Settings from the environment; refuses to start without secrets |
| `internal/server` | The router and middleware order |
| `internal/httpx` | Response envelope, strict JSON decoding, middleware |
| `internal/auth` | Access tokens and the route guard |
| `internal/secure` | Field encryption, random tokens, signed payloads |
| `internal/ratelimit` | Redis rate limits shared by every instance |
| `internal/audit` | The append-only audit log |
| `internal/db` | The Postgres pool, statement timeout and query counting |

Each feature gets its own `internal/<domain>` package with its SQL, handlers and tests.

## Rules every endpoint follows

1. **In the contract first.** Add it to `api/openapi.yaml`, then build it.
2. **Three queries or fewer.** Every response reports its query count in
   `Server-Timing`; a request over budget is logged. Shape endpoints around
   what a screen needs.
3. **Authorization in one place, tested from the wrong side.** Every endpoint
   has a test that calls it as a user who must be refused.
4. **Strict input.** Decode with `httpx.DecodeJSON`; unknown fields are errors.
5. **The server decides money.** Amounts are computed here, in integer kobo,
   never taken from the client.
6. **Slow work goes to the worker.** Email, push, refunds and settlement never
   run inside a request.
7. **Errors are `apierr.Error`.** Anything else becomes a generic 500 and the
   detail stays in the logs.
8. **Sensitive actions are audited** with `audit.Record`, inside the same
   transaction as the change.

## Security base

- No default secrets: the process exits at startup if one is missing or malformed.
- Access tokens last 15 minutes and are signed with Ed25519; only that algorithm is accepted.
- Postgres and Redis must use TLS in staging and production.
- CORS is an exact allowlist; there is no wildcard and no cookies.
- The caller's address comes from the trusted end of `X-Forwarded-For`, so it can't be spoofed to dodge rate limits.
- Rate limits live in Redis and refuse requests if Redis is unreachable.
- Sensitive columns are encrypted with AES-256-GCM and bound to their row.
- Ticket barcodes are signed, so scanners can verify them offline.
- The audit log can't be updated, deleted or truncated.
- CI runs `govulncheck`, `staticcheck` and `gosec`; a finding fails the build.

## Environments

Each environment (local, staging, production) has its own keys from
`make keys`, held in a secrets manager. Never copy a key between
environments, and never commit `.env`.
