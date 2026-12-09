// The load test for the plan's speed budget: server time under 50 ms at the
// median and 500 ms at p99, every read within 3 queries and every write
// within 8. Run it against a seeded local API (see loadtest/README.md):
//
//   k6 run loadtest/vera.js
//
// Server time and query counts are read from each response's Server-Timing
// header, so they're what the API spent, not the network around it.
import http from 'k6/http';
import exec from 'k6/execution';
import { check } from 'k6';
import { Trend, Counter } from 'k6/metrics';

const seed = JSON.parse(open(__ENV.SEED || '../bin/loadtest/seed.json'));
const BASE = __ENV.BASE || seed.base;
const DURATION = __ENV.DURATION || '3m';

const serverMs = new Trend('server_ms', true);
const readQueries = new Trend('read_queries');
const writeQueries = new Trend('write_queries');
const overBudget = new Counter('over_query_budget');
const limited = new Counter('rate_limited');

// Rates stay under the per-address limits, since every request comes from
// this one machine: public reads share 6,000 a minute (100 a second).
export const options = {
  scenarios: {
    public_reads: { executor: 'constant-arrival-rate', exec: 'publicReads', rate: 70, timeUnit: '1s', duration: DURATION, preAllocatedVUs: 40, maxVUs: 200 },
    signed_in_reads: { executor: 'constant-arrival-rate', exec: 'signedInReads', rate: 60, timeUnit: '1s', duration: DURATION, preAllocatedVUs: 40, maxVUs: 200 },
    search: { executor: 'constant-arrival-rate', exec: 'search', rate: 5, timeUnit: '1s', duration: DURATION, preAllocatedVUs: 5, maxVUs: 20 },
    writes: { executor: 'constant-arrival-rate', exec: 'writes', rate: 15, timeUnit: '1s', duration: DURATION, preAllocatedVUs: 10, maxVUs: 60 },
    // Doors open: a burst of scans, each ticket once.
    door: {
      executor: 'constant-arrival-rate', exec: 'door', rate: 40, timeUnit: '1s', duration: '60s', startTime: '30s',
      preAllocatedVUs: 20, maxVUs: 100,
    },
  },
  thresholds: {
    server_ms: ['p(50)<50', 'p(99)<500'],
    http_req_failed: ['rate<0.01'],
    read_queries: ['max<=3'],
    write_queries: ['max<=8'],
  },
};

// ONLY=door,writes runs just those scenarios, for finding which one hurts.
if (__ENV.ONLY) {
  const keep = __ENV.ONLY.split(',');
  for (const name of Object.keys(options.scenarios)) {
    if (!keep.includes(name)) delete options.scenarios[name];
    else delete options.scenarios[name].startTime;
  }
}

function pick(list) {
  return list[Math.floor(Math.random() * list.length)];
}

function auth(token) {
  return { headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' } };
}

// record keeps server time and queries, and checks the answer.
function record(res, name, isWrite) {
  const timing = res.headers['Server-Timing'] || '';
  const total = /total;dur=([\d.]+)/.exec(timing);
  const queries = /desc="(\d+) queries"/.exec(timing);
  const tags = { endpoint: name };
  if (total) serverMs.add(parseFloat(total[1]), tags);
  if (queries) {
    const n = parseInt(queries[1], 10);
    (isWrite ? writeQueries : readQueries).add(n, tags);
    if (n > (isWrite ? 8 : 3)) overBudget.add(1, tags);
  }
  if (res.status === 429) limited.add(1, tags);
  check(res, { [`${name} ok`]: (r) => r.status >= 200 && r.status < 300 });
}

// Fan i holds free tickets to these two events (see cmd/loadseed).
function heldEvents(i) {
  const n = seed.events.length;
  return [seed.events[i % n], seed.events[(i * 7 + 3) % n]];
}

export function publicReads() {
  const event = pick(seed.events);
  const fan = pick(seed.fans);
  const roll = Math.random();
  if (roll < 0.4) {
    record(http.get(`${BASE}/v2/events/${event}`, auth(fan.token)), 'event page');
  } else if (roll < 0.75) {
    record(http.get(`${BASE}/v2/discover?when=week&city=Lagos&limit=20`, auth(fan.token)), 'discover');
  } else {
    record(http.get(`${BASE}/v2/discover/map?lat=6.46&lng=3.41&radiusKm=10`, auth(fan.token)), 'map');
  }
}

export function signedInReads() {
  const i = Math.floor(Math.random() * seed.fans.length);
  const fan = seed.fans[i];
  const roll = Math.random();
  if (roll < 0.35) {
    record(http.get(`${BASE}/v2/home?tz=Africa/Lagos`, auth(fan.token)), 'home');
  } else if (roll < 0.55) {
    record(http.get(`${BASE}/v2/me/tickets`, auth(fan.token)), 'my tickets');
  } else if (roll < 0.7) {
    record(http.get(`${BASE}/v2/me/notifications`, auth(fan.token)), 'notifications');
  } else if (roll < 0.8) {
    record(http.get(`${BASE}/v2/conversations`, auth(fan.token)), 'conversations');
  } else if (roll < 0.9) {
    record(http.get(`${BASE}/v2/me/event-chats`, auth(fan.token)), 'event chats');
  } else {
    record(http.get(`${BASE}/v2/events/${heldEvents(i)[0]}/feed`, auth(fan.token)), 'feed');
  }
}

export function search() {
  const fan = pick(seed.fans);
  record(http.get(`${BASE}/v2/search?q=load`, auth(fan.token)), 'search');
}

export function writes() {
  const i = Math.floor(Math.random() * seed.fans.length);
  const fan = seed.fans[i];
  const event = heldEvents(i)[Math.floor(Math.random() * 2)];
  const roll = Math.random();
  if (roll < 0.5) {
    const body = JSON.stringify({ body: 'See you there!', clientId: `k6-${exec.scenario.iterationInTest}-${Date.now()}` });
    record(http.post(`${BASE}/v2/events/${event}/chat/messages`, body, auth(fan.token)), 'chat message', true);
  } else if (roll < 0.75) {
    record(http.post(`${BASE}/v2/events/${pick(seed.events)}/save`, null, auth(fan.token)), 'save event', true);
  } else {
    record(http.del(`${BASE}/v2/events/${pick(seed.events)}/save`, null, auth(fan.token)), 'unsave event', true);
  }
}

export function door() {
  const code = seed.tonight.codes[exec.scenario.iterationInTest % seed.tonight.codes.length];
  const url = `${BASE}/v2/events/${seed.tonight.eventId}/dates/${seed.tonight.dateId}/check-in`;
  record(http.post(url, JSON.stringify({ code }), auth(seed.tonight.host.token)), 'check-in', true);
}
