/* Phase 0 of the performance plan: every request is timed and its database
   round trips are counted against it, even when requests run at once. */

const request = require("supertest");
const app = require("../app");
const { signAccessToken } = require("../utils/jwt");
const { createUser } = require("./fixtures");
const { resetMetrics, summarize } = require("../services/perf-metrics.service");

const auth = (user) => `Bearer ${signAccessToken({ userId: String(user._id) })}`;

const queriesFrom = (res) => {
  const header = String(res.headers["server-timing"] || "");
  const match = /desc="(\d+) queries"/.exec(header);
  return match ? Number(match[1]) : null;
};

describe("request metrics", () => {
  beforeEach(() => resetMetrics());

  test("a request reports its database round trips and total time", async () => {
    const me = await createUser();
    const res = await request(app).get("/api/users/me").set("Authorization", auth(me));

    expect(res.status).toBe(200);
    expect(res.headers["server-timing"]).toMatch(/db;dur=[\d.]+;desc="\d+ queries", total;dur=[\d.]+/);
    /* Auth alone loads the user before the handler does any work. */
    expect(queriesFrom(res)).toBeGreaterThanOrEqual(1);
  });

  test("concurrent requests each count only their own queries", async () => {
    const me = await createUser();
    const alone = queriesFrom(await request(app).get("/api/users/me").set("Authorization", auth(me)));

    const together = await Promise.all(
      Array.from({ length: 5 }, () => request(app).get("/api/users/me").set("Authorization", auth(me))),
    );

    expect(together.map(queriesFrom)).toEqual(Array(5).fill(alone));
  });

  test("samples are grouped by route pattern, not by raw URL", async () => {
    const me = await createUser();
    await request(app).get(`/api/users/by-id/${me._id}`).set("Authorization", auth(me));
    await request(app).get(`/api/users/by-id/${(await createUser())._id}`).set("Authorization", auth(me));

    const row = summarize().routes.find((entry) => entry.route === "/api/users/by-id/:userId");
    expect(row).toMatchObject({ method: "GET", count: 2 });
    expect(row.avgQueries).toBeGreaterThan(0);
  });

  test("only platform admins can read the numbers", async () => {
    const member = await createUser();
    const admin = await createUser({ isPlatformAdmin: true });

    const denied = await request(app).get("/api/admin/perf").set("Authorization", auth(member));
    expect(denied.status).toBe(403);

    const allowed = await request(app).get("/api/admin/perf").set("Authorization", auth(admin));
    expect(allowed.status).toBe(200);
    expect(Array.isArray(allowed.body.data.routes)).toBe(true);
  });
});
