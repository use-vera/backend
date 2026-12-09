const env = require("../config/env");
const { ensureDbMetrics } = require("../config/db-metrics");
const { recordRequest } = require("../services/perf-metrics.service");
const { runWithRequestContext } = require("../utils/request-context");

const elapsedMs = (start) => Number(process.hrtime.bigint() - start) / 1e6;

/* The route pattern, never the raw URL: /api/events/:eventId, not one id per row. */
const routeOf = (req) => (req.route ? `${req.baseUrl}${req.route.path}` : "unmatched");

/**
 * Times every request and counts its database round trips. Adds a
 * Server-Timing header (readable in browser dev tools and by clients),
 * records the sample for /api/admin/perf, and logs requests over budget.
 * Mounted first so it also covers routes registered before the body parsers.
 */
const requestMetrics = (req, res, next) => {
  ensureDbMetrics();

  const start = process.hrtime.bigint();
  const context = { queries: 0, dbMs: 0 };

  const writeHead = res.writeHead;
  res.writeHead = function writeHeadWithTiming(...args) {
    if (!res.headersSent) {
      res.setHeader(
        "Server-Timing",
        `db;dur=${context.dbMs.toFixed(1)};desc="${context.queries} queries", total;dur=${elapsedMs(start).toFixed(1)}`,
      );
    }
    return writeHead.apply(this, args);
  };

  res.on("finish", () => {
    const sample = {
      method: req.method,
      route: routeOf(req),
      status: res.statusCode,
      durationMs: elapsedMs(start),
      dbMs: context.dbMs,
      queries: context.queries,
    };

    recordRequest(sample);

    const overBudget =
      sample.durationMs >= env.perfSlowRequestMs || sample.queries >= env.perfMaxQueriesPerRequest;

    if (env.perfLogSlowRequests && overBudget) {
      // eslint-disable-next-line no-console
      console.warn(
        JSON.stringify({
          type: "slow_request",
          method: sample.method,
          route: sample.route,
          status: sample.status,
          ms: Math.round(sample.durationMs),
          dbMs: Math.round(sample.dbMs),
          queries: sample.queries,
        }),
      );
    }
  });

  runWithRequestContext(context, next);
};

module.exports = requestMetrics;
