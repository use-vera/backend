/**
 * Phase 0 baseline (strategy/performance-plan.md): seeds a realistic data set
 * in a throwaway in-memory database, calls the app's busiest routes as a
 * signed-in user, and prints queries and time per route.
 *
 * Query counts don't depend on the machine or the network, so they are the
 * number to compare before and after a fix. Times here are local and only
 * show relative cost; production times come from GET /api/admin/perf.
 *
 *   node scripts/perf-baseline.js            # table
 *   node scripts/perf-baseline.js --json     # machine-readable
 */

process.env.NODE_ENV = "test";
process.env.PAYSTACK_SECRET_KEY = "";
process.env.PERF_LOG_SLOW_REQUESTS = "false";

const mongoose = require("mongoose");
const { MongoMemoryReplSet } = require("mongodb-memory-server");
const request = require("supertest");

const ROUNDS = 5;
const HOUR = 60 * 60 * 1000;
const DAY = 24 * HOUR;

const month = (date) => `${date.getUTCFullYear()}-${String(date.getUTCMonth() + 1).padStart(2, "0")}`;

const seed = async () => {
  const { createUser, createEvent, createPaidTicket } = require("../src/test/fixtures");
  const Follow = require("../src/models/follow.model");
  const SavedEvent = require("../src/models/saved-event.model");

  const viewer = await createUser({ fullName: "Ada Viewer", state: "Lagos" });
  const friends = await Promise.all(Array.from({ length: 10 }, (_, i) => createUser({ fullName: `Friend ${i}`, state: "Lagos" })));
  const hosts = await Promise.all(Array.from({ length: 8 }, (_, i) => createUser({ fullName: `Host ${i}`, state: "Lagos" })));

  /* 48 upcoming events over the next three weeks, spread across hosts. */
  const events = [];
  for (let i = 0; i < 48; i += 1) {
    const startsAt = new Date(Date.now() + (6 + i * 10) * HOUR);
    events.push(
      await createEvent({
        organizerUserId: hosts[i % hosts.length]._id,
        name: `Event ${i}`,
        state: "Lagos",
        latitude: 6.43 + (i % 12) * 0.01,
        longitude: 3.38 + (i % 9) * 0.01,
        startsAt,
        endsAt: new Date(startsAt.getTime() + 4 * HOUR),
        ticketPriceNaira: 5000 + (i % 5) * 2500,
      }),
    );
  }

  await Follow.insertMany([
    ...hosts.slice(0, 4).map((host) => ({ followerUserId: viewer._id, followingUserId: host._id })),
    ...friends.map((friend) => ({ followerUserId: viewer._id, followingUserId: friend._id })),
  ]);

  /* Friends hold tickets, so "friends going" has something to find. */
  for (let i = 0; i < friends.length; i += 1) {
    await createPaidTicket({ event: events[i * 3], buyerUserId: friends[i]._id });
  }
  for (let i = 0; i < 3; i += 1) {
    await createPaidTicket({ event: events[i * 5 + 1], buyerUserId: viewer._id });
  }
  await SavedEvent.insertMany(events.slice(0, 6).map((event) => ({ userId: viewer._id, eventId: event._id })));

  return { viewer, events };
};

const main = async () => {
  const replSet = await MongoMemoryReplSet.create({ replSet: { count: 1, storageEngine: "wiredTiger" } });
  await mongoose.connect(replSet.getUri(), { monitorCommands: true });

  const app = require("../src/app");
  const { signAccessToken } = require("../src/utils/jwt");
  const { resetMetrics, summarize } = require("../src/services/perf-metrics.service");

  const { viewer, events } = await seed();
  const token = `Bearer ${signAccessToken({ userId: String(viewer._id) })}`;
  const eventId = String(events[3]._id);

  const routes = [
    ["Home", "/api/events/discover/home"],
    ["Trending", "/api/events/discover/trending"],
    ["Discover list", "/api/events/discover/list?when=week"],
    ["Calendar", `/api/events/discover/calendar?month=${month(new Date(Date.now() + DAY))}`],
    ["Map pins", "/api/events/map/pins?lat=6.45&lng=3.4"],
    ["Event page", `/api/events/${eventId}`],
    ["My tickets", "/api/events/tickets/me"],
    ["Saved events", "/api/events/saved"],
    ["Saved ids", "/api/events/saved/ids"],
    ["Feed", "/api/events/feed"],
    ["Chat threads", "/api/chats/threads"],
    ["Unread summary", "/api/chats/unread-summary"],
    ["Notifications", "/api/notifications/me"],
    ["Me", "/api/users/me"],
    ["Wallet", "/api/wallet"],
    ["Following", `/api/follows/${viewer._id}/following`],
  ];

  /* One warm-up pass so first-call costs (index builds, JIT) don't skew the numbers. */
  for (const [, path] of routes) await request(app).get(path).set("Authorization", token);

  /* Each route in its own measurement window, so its row is unambiguous. */
  const rows = [];
  for (const [name, path] of routes) {
    resetMetrics();
    let status = 0;
    for (let round = 0; round < ROUNDS; round += 1) {
      status = (await request(app).get(path).set("Authorization", token)).status;
    }
    const [row] = summarize().routes;
    rows.push({ screen: name, route: row.route, status, queries: row.avgQueries, dbMs: row.avgDbMs, p50Ms: row.p50Ms });
  }

  if (process.argv.includes("--json")) {
    process.stdout.write(`${JSON.stringify(rows, null, 2)}\n`);
  } else {
    const line = (cells) => `| ${cells.join(" | ")} |`;
    console.log(line(["Screen", "Route", "Status", "Queries", "DB ms", "Local p50 ms"]));
    console.log(line(["---", "---", "---", "---", "---", "---"]));
    for (const row of rows.sort((a, b) => (b.queries ?? 0) - (a.queries ?? 0))) {
      console.log(line([row.screen, row.route, row.status, row.queries, row.dbMs, row.p50Ms]));
    }
  }

  await mongoose.disconnect();
  await replSet.stop();
};

main().catch((error) => {
  console.error(error);
  process.exit(1);
});
