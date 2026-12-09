# Load test

k6 checks the API against the plan's speed budget: server time under 50 ms
at the median and 500 ms at p99, no more than 1% failed requests, at most 3
queries per read and 8 per write. Server time and query counts come from each
response's `Server-Timing` header, so they measure the API, not the network.

## Running it locally

```bash
brew install k6
make up && make migrate
go build -o bin/api ./cmd/api && go build -o bin/loadseed ./cmd/loadseed
PORT=8099 ./bin/api                                   # in its own terminal
./bin/loadseed -base http://localhost:8099            # people, events, tickets
k6 run loadtest/vera.js
```

`loadseed` only runs in development and test. It signs its people in
straight in the database and writes their tokens (valid for an hour) to
`bin/loadtest/seed.json`, which is git-ignored. Everything else it makes
through the API.

`ONLY=public_reads,door k6 run loadtest/vera.js` runs some scenarios on their
own, which helps find the one that hurts. `DURATION=1m` shortens a run.

## What it sends

| Scenario | Rate | Requests |
| --- | --- | --- |
| public_reads | 70/s | event pages, Discover, the map |
| signed_in_reads | 60/s | Home, tickets, notifications, conversations, event chats, feeds |
| search | 5/s | search |
| writes | 15/s | event chat messages, saving and unsaving events |
| door | 40/s for 60 s | a burst of check-ins, each ticket once |

Every request comes from one machine, so rates stay under the per-address
limits (public reads share 6,000 a minute). Against staging, raise the rates
and run k6 from several machines.

## Results

9 December, on a laptop (10 cores) running k6, the API and Postgres together,
with about 3,000 events within 10 km of the map's centre: 163 requests a
second for 3 minutes, median 2.2 ms, p99 28 ms, no failures, at most 3
queries per read and 5 per write. The first run found the map taking 1.4 s:
the planner guessed one nearby event instead of thousands and scanned every
date once per event. The map now looks up each event's first date through
the dates index.
