# Vera backend v2

The Go and Postgres backend for Vera. It replaces the Node.js and MongoDB
backend on the `main` branch of this repository. The full plan is in the app
repository at `strategy/backend-v2-plan.md`.

Status: milestones 1 to 6 are built: identity; events and discovery;
tickets and payments; the door; money (a double-entry wallet,
settlement, payout accounts, withdrawals, resale with offers, featured
days, sales, insights and exports); and social and realtime (the
notification inbox and push, the realtime socket, direct messages, event
chat, uploads, the event feed and Together groups). Milestone 7 (the
assistant and safety) is under way: waitlists hear about resale tickets,
and Vera's assistant answers (Ollama locally, Claude in production).
Emergency reports are next.

To try the API, import `api/postman/vera-v2.postman_collection.json` into
Postman, set `email`, and run "1. Sign in" (the code is in `make worker`'s output).

There are no passwords. The app and the web both sign in with a code sent to
the person's email.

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

`go run ./cmd/api`, `go run ./cmd/worker` and `go run ./cmd/migrate` read
`.env` themselves when run locally (never in staging or production).

Emails are sent by the worker, so run it in a second terminal:

```bash
make worker
```

Locally (`EMAIL_PROVIDER=log`) the worker prints each email instead of
sending it, including the sign-in code. To sign in, request a code and read
it from the worker's output.

Local Postgres is on port 5544 and Redis on 6380, so they don't clash with
other projects.

## Commands

| Command | What it does |
| --- | --- |
| `make up` / `make down` | Start or stop local Postgres (with PostGIS) and Redis |
| `make keys` | Print a fresh set of secrets for one environment |
| `make migrate` | Apply database migrations (Vera's, then the job queue's) |
| `make sqlc` | Regenerate typed query code after changing `db/queries` or a migration |
| `make run` / `make worker` | Run the API or the background worker |
| `make test` | Unit tests, with the race detector |
| `make test-integration` | Tests that need the local database |
| `make check` | Format, vet and unit tests: what CI runs first |

## Layout

| Path | Purpose |
| --- | --- |
| `cmd/api`, `cmd/worker`, `cmd/migrate`, `cmd/keygen` | The programs |
| `api/openapi.yaml` | The API contract, written before the code |
| `db/migrations` | SQL migrations (goose) |
| `db/queries` | Hand-written SQL; `sqlc` turns it into typed Go |
| `internal/config` | Settings from the environment; refuses to start without secrets |
| `internal/server` | The router and middleware order |
| `internal/httpx` | Response envelope, strict JSON decoding, middleware |
| `internal/auth` | Access tokens and the route guard |
| `internal/secure` | Field encryption, random tokens, signed payloads |
| `internal/ratelimit` | Redis rate limits shared by every instance |
| `internal/audit` | The append-only audit log |
| `internal/db` | The Postgres pool, statement timeout and query counting |
| `internal/jobs` | The background queue (River); payloads are encrypted |
| `internal/mail` | Email sending and templates |
| `internal/identity` | Sign-in codes, sessions, the user's own account, settings, email change, deletion, push tokens |
| `internal/people` | Public profiles, following, blocking, people search |
| `internal/events` | Categories, venues, events and their tiers, door staff, the event page, saved events |
| `internal/discovery` | Home, Discover, the map, the calendar and search |
| `internal/pages` | Event landing pages: themes, checked blocks, addresses that never die |
| `internal/tickets` | Checkout, seat holds, Paystack confirmation, the wallet, signed barcodes |
| `internal/door` | Check-in online and offline, the door list, door phones |
| `internal/wallet` | The ledger, balances, settlement, payout accounts, withdrawals |
| `internal/featured` | Paid days on Home |
| `internal/notify` | The notification inbox, push through Expo, event reminders |
| `internal/messaging` | Conversations: direct messages, event chat with mentions (and Together group chats) |
| `internal/uploads` | Signed direct uploads to Cloudinary, checked before use |
| `internal/feed` | An event's feed: posts with photos and videos, likes, comments |
| `internal/together` | Going together: groups, invites, sending tickets, paying the owner back |
| `internal/realtime` | The WebSocket: tickets, topics, and events published with Postgres NOTIFY |
| `internal/paystack` | The Paystack client and webhook signatures |
| `internal/geo` | Which country a point is in |
| `internal/cursor` | Page cursors for lists |
| `internal/testapp` | The whole API against the local database, for integration tests |

Each feature gets its own `internal/<domain>` package with its SQL, handlers and tests.

## Rules every endpoint follows

1. **In the contract first.** Add it to `api/openapi.yaml`, then build it.
2. **Three queries or fewer for a read; eight for a write.** Every response
   reports its query count in `Server-Timing`; a request over budget is
   logged, and tests assert the count. Shape endpoints around what a screen needs.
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
- Refresh tokens are stored hashed, work once, and are replaced on every use. A replaced token used again later ends the session.
- Signing out, or ending a session, takes effect immediately through Redis, with no database query per request.
- No passwords anywhere: nothing to guess, reuse or leak. Sign-in codes are stored as keyed hashes, expire in 10 minutes, work once and lock after 5 wrong tries.
- Codes for changes made while signed in (new email, deleting the account) are bound to the account, so one account's code can't act on another.
- Changing the email tells the old address; requesting it doesn't reveal whether another account uses the new one.
- Push tokens belong to a session and are encrypted; signing a device out stops its pushes.
- The realtime socket opens with a single-use 30-second ticket, never an access token in a URL; web pages must come from an allowed origin; an open socket closes within a minute of its session ending (checked in Postgres, since Redis forgets revocations once access tokens expire).
- Realtime events go out with Postgres NOTIFY inside the change's transaction, so nothing is announced for a change that rolled back. Clients send nothing over the socket except which topics to follow; every write is an HTTP request.
- Messages: only members see a conversation; only the sender edits or unsends; a block or a deleted account closes a direct conversation (still readable). A retried send with the same clientId posts once, even when retries race. Deleting an account unsends everything the person wrote. An event's chat is open to its host, door staff and ticket holders only; mentions only reach people in it, and only the host may mention everyone (5 times an hour).
- Uploads go straight to Cloudinary under a permission the server signs for one file it names, with fixed formats and no overwriting. Cloudinary can't limit size, so each file is looked up and checked (kind, format, size) before a post may use it, and it can be used once. The API secret never leaves the server.
- Together paybacks: the server sets the amount (the ticket's price plus Paystack's fee, gross-up so the owner gets the full price); a payment counts only when Paystack confirms it, once; one that can't count is refunded; a called-off date refunds paid shares. Every payback and refund is a balanced ledger write.
- A push job carries only notification ids; the worker reads the rest. Nobody is notified about someone they've blocked, or who blocked them.
- Someone who has blocked you looks exactly like someone who doesn't exist.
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
