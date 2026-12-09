/**
 * In-memory request timings per route, for Phase 0 of the performance plan.
 *
 * Each process keeps the most recent samples for every route, so the
 * percentiles reflect current behaviour rather than the whole uptime. The
 * numbers are per instance and reset on restart: enough to find the slow
 * routes, not a replacement for a metrics system.
 */

const SAMPLES_PER_ROUTE = 500;

const routes = new Map();
let startedAt = new Date();

const percentile = (sorted, fraction) => {
  if (!sorted.length) return 0;
  const index = Math.min(sorted.length - 1, Math.ceil(fraction * sorted.length) - 1);
  return sorted[Math.max(0, index)];
};

const round = (value) => Math.round(value * 10) / 10;

const recordRequest = ({ method, route, status, durationMs, dbMs, queries }) => {
  const key = `${method} ${route}`;
  let entry = routes.get(key);

  if (!entry) {
    entry = { method, route, count: 0, errors: 0, samples: [] };
    routes.set(key, entry);
  }

  entry.count += 1;
  if (status >= 500) entry.errors += 1;

  /* A ring buffer: once full, each new sample replaces the oldest. */
  const sample = { durationMs, dbMs, queries };
  if (entry.samples.length < SAMPLES_PER_ROUTE) {
    entry.samples.push(sample);
  } else {
    entry.samples[(entry.count - 1) % SAMPLES_PER_ROUTE] = sample;
  }
};

const summarize = () => {
  const rows = [...routes.values()].map((entry) => {
    const durations = entry.samples.map((sample) => sample.durationMs).sort((a, b) => a - b);
    const queries = entry.samples.map((sample) => sample.queries);
    const dbTotal = entry.samples.reduce((total, sample) => total + sample.dbMs, 0);
    const queryTotal = queries.reduce((total, value) => total + value, 0);

    return {
      method: entry.method,
      route: entry.route,
      count: entry.count,
      errors: entry.errors,
      p50Ms: round(percentile(durations, 0.5)),
      p95Ms: round(percentile(durations, 0.95)),
      p99Ms: round(percentile(durations, 0.99)),
      maxMs: round(durations.at(-1) || 0),
      avgDbMs: round(dbTotal / entry.samples.length),
      avgQueries: round(queryTotal / entry.samples.length),
      maxQueries: Math.max(...queries),
    };
  });

  return {
    since: startedAt.toISOString(),
    samplesPerRoute: SAMPLES_PER_ROUTE,
    routes: rows.sort((a, b) => b.p95Ms - a.p95Ms),
  };
};

const resetMetrics = () => {
  routes.clear();
  startedAt = new Date();
};

module.exports = { recordRequest, summarize, resetMetrics };
