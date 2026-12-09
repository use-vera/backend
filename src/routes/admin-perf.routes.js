const express = require("express");
const authMiddleware = require("../middlewares/auth.middleware");
const requireAdmin = require("../middlewares/require-admin.middleware");
const { summarize, resetMetrics } = require("../services/perf-metrics.service");

const router = express.Router();

router.use(authMiddleware, requireAdmin);

/* Per-route timings and query counts for this instance, slowest p95 first. */
router.get("/", (_req, res) => {
  res.status(200).json({ success: true, data: summarize() });
});

/* Start a fresh measurement window, e.g. after a deploy. */
router.delete("/", (_req, res) => {
  resetMetrics();
  res.status(200).json({ success: true, data: summarize() });
});

module.exports = router;
