const { AsyncLocalStorage } = require("node:async_hooks");

/**
 * Per-request state that follows a request through every await, so code far
 * from the HTTP layer (the database driver's events) can attribute work to
 * the request that caused it.
 */
const storage = new AsyncLocalStorage();

const runWithRequestContext = (context, callback) => storage.run(context, callback);

const getRequestContext = () => storage.getStore();

module.exports = { runWithRequestContext, getRequestContext };
