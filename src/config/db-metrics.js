const mongoose = require("mongoose");
const { getRequestContext } = require("../utils/request-context");

/* Connection housekeeping, not work a request asked for. */
const IGNORED_COMMANDS = new Set([
  "hello",
  "isMaster",
  "ismaster",
  "ping",
  "saslStart",
  "saslContinue",
  "endSessions",
  "buildInfo",
]);

/* A safety net: a command whose end event never arrives must not leak memory. */
const MAX_IN_FLIGHT = 10000;

const instrumented = new WeakSet();

const commandKey = (event) => `${event.connectionId}:${event.requestId}`;

/**
 * Counts every database round trip (finds, populates, aggregates, writes)
 * against the request that caused it, using the driver's command monitoring.
 * The request is found through the async context at the moment the command
 * starts; the end event can fire outside it, so the two are paired by id.
 *
 * The driver emits these events only if the connection was opened with
 * `monitorCommands: true` (config/db.js); switching it on later does nothing.
 */
const attachDbMetrics = (client) => {
  if (!client || instrumented.has(client)) return;
  instrumented.add(client);

  const inFlight = new Map();

  client.on("commandStarted", (event) => {
    if (IGNORED_COMMANDS.has(event.commandName)) return;
    const context = getRequestContext();
    if (!context || inFlight.size >= MAX_IN_FLIGHT) return;
    inFlight.set(commandKey(event), context);
  });

  const finish = (event) => {
    const key = commandKey(event);
    const context = inFlight.get(key);
    if (!context) return;
    inFlight.delete(key);
    context.queries += 1;
    context.dbMs += Number(event.duration || 0);
  };

  client.on("commandSucceeded", finish);
  client.on("commandFailed", finish);
};

/** Instruments mongoose's client once it exists; safe to call on every request. */
const ensureDbMetrics = () => {
  if (mongoose.connection.readyState !== 1) return;
  attachDbMetrics(mongoose.connection.getClient());
};

module.exports = { attachDbMetrics, ensureDbMetrics };
