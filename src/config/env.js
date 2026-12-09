const dotenv = require("dotenv");

dotenv.config();

const toNumber = (value, fallback) => {
  const parsed = Number(value);
  return Number.isNaN(parsed) ? fallback : parsed;
};

const toBoolean = (value, fallback) => {
  if (value === undefined) {
    return fallback;
  }

  if (typeof value === "boolean") {
    return value;
  }

  const normalized = String(value).trim().toLowerCase();

  if (["1", "true", "yes", "y", "on"].includes(normalized)) {
    return true;
  }

  if (["0", "false", "no", "n", "off"].includes(normalized)) {
    return false;
  }

  return fallback;
};

const toList = (value, fallback) => {
  if (!value || !String(value).trim()) {
    return fallback;
  }

  return String(value)
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean);
};

const nodeEnv = process.env.NODE_ENV || "development";
const configuredMongoUri = process.env.MONGO_URI;

const env = {
  nodeEnv,
  host: process.env.HOST || "0.0.0.0",
  port: toNumber(process.env.PORT, 5050),
  mongoUri: configuredMongoUri,
  mongoUriFallback: process.env.MONGO_URI_FALLBACK || "",
  mongoAutoIndex: toBoolean(
    process.env.MONGO_AUTO_INDEX,
    nodeEnv !== "production",
  ),
  mongoForceIpv4: toBoolean(process.env.MONGO_FORCE_IPV4, false),
  mongoServerSelectionTimeoutMs: toNumber(
    process.env.MONGO_SERVER_SELECTION_TIMEOUT_MS,
    12000,
  ),
  mongoConnectTimeoutMs: toNumber(process.env.MONGO_CONNECT_TIMEOUT_MS, 12000),
  mongoSocketTimeoutMs: toNumber(process.env.MONGO_SOCKET_TIMEOUT_MS, 45000),
  /* Performance budgets (strategy/performance-plan.md): a request at or over
     either one is logged as a slow_request line. Off in tests, where timing
     depends on the machine and would only add noise. */
  perfSlowRequestMs: toNumber(process.env.PERF_SLOW_REQUEST_MS, 200),
  perfMaxQueriesPerRequest: toNumber(process.env.PERF_MAX_QUERIES_PER_REQUEST, 8),
  perfLogSlowRequests: toBoolean(process.env.PERF_LOG_SLOW_REQUESTS, nodeEnv !== "test"),
  jwtSecret: process.env.JWT_SECRET || "vera_dev_secret_change_me",
  jwtExpiresIn: process.env.JWT_EXPIRES_IN || "7d",
  jwtRefreshSecret:
    process.env.JWT_REFRESH_SECRET ||
    process.env.JWT_SECRET ||
    "vera_dev_refresh_secret_change_me",
  jwtRefreshExpiresIn: process.env.JWT_REFRESH_EXPIRES_IN || "30d",
  /* Long enough to survive a slow handshake, short enough that a token
     sitting in browser memory is worth little. */
  realtimeTokenExpiresIn: process.env.REALTIME_TOKEN_EXPIRES_IN || "2m",
  bcryptSaltRounds: toNumber(process.env.BCRYPT_SALT_ROUNDS, 12),
  corsOrigins: toList(process.env.CORS_ORIGINS, ["*"]),
  corsAllowCredentials: toBoolean(process.env.CORS_ALLOW_CREDENTIALS, false),
  presenceMonitorEnabled: toBoolean(process.env.PRESENCE_MONITOR_ENABLED, true),
  presenceMonitorTickMs: toNumber(
    process.env.PRESENCE_MONITOR_TICK_MS,
    60 * 1000,
  ),
  emergencyMonitorEnabled: toBoolean(
    process.env.EMERGENCY_MONITOR_ENABLED,
    true,
  ),
  emergencyMonitorTickMs: toNumber(
    process.env.EMERGENCY_MONITOR_TICK_MS,
    15 * 1000,
  ),
  eventCancellationRefundMonitorEnabled: toBoolean(
    process.env.EVENT_CANCELLATION_REFUND_MONITOR_ENABLED,
    true,
  ),
  eventCancellationRefundMonitorTickMs: toNumber(
    process.env.EVENT_CANCELLATION_REFUND_MONITOR_TICK_MS,
    60 * 1000,
  ),
  eventReminderEnabled: toBoolean(process.env.EVENT_REMINDER_ENABLED, true),
  eventReminderTickMs: toNumber(
    process.env.EVENT_REMINDER_TICK_MS,
    5 * 60 * 1000,
  ),
  chatReminderEnabled: toBoolean(process.env.CHAT_REMINDER_ENABLED, true),
  chatReminderTickMs: toNumber(
    process.env.CHAT_REMINDER_TICK_MS,
    5 * 60 * 1000,
  ),
  chatReminderDelayMinutes: toNumber(
    process.env.CHAT_REMINDER_DELAY_MINUTES,
    120,
  ),
  ticketTodoReminderEnabled: toBoolean(
    process.env.TICKET_TODO_REMINDER_ENABLED,
    true,
  ),
  ticketTodoReminderTickMs: toNumber(
    process.env.TICKET_TODO_REMINDER_TICK_MS,
    5 * 60 * 1000,
  ),
  ticketResaleMonitorEnabled: toBoolean(
    process.env.TICKET_RESALE_MONITOR_ENABLED,
    true,
  ),
  ticketResaleMonitorTickMs: toNumber(
    process.env.TICKET_RESALE_MONITOR_TICK_MS,
    5 * 60 * 1000,
  ),
  eventMemoryRetentionDays: toNumber(
    process.env.EVENT_MEMORY_RETENTION_DAYS,
    14,
  ),
  /**
   * How long a vendor has to pay a stall fee before the spot goes back.
   *
   * A held spot is a spot the organizer cannot sell to anyone else, so the
   * hold has to end by itself rather than waiting for someone to notice.
   */
  stallFeeHoldHours: toNumber(process.env.STALL_FEE_HOLD_HOURS, 4),
  stallHoldMonitorEnabled: toBoolean(
    process.env.STALL_HOLD_MONITOR_ENABLED,
    true,
  ),
  stallHoldMonitorTickMs: toNumber(
    process.env.STALL_HOLD_MONITOR_TICK_MS,
    5 * 60 * 1000,
  ),
  /* Email. "none" keeps development quiet: mail is rendered and logged but
     never sent, so nobody needs a provider account to run the app. */
  emailProvider: (process.env.EMAIL_PROVIDER || "none").trim().toLowerCase(),
  emailFrom: process.env.EMAIL_FROM || "Vera <no-reply@vera.app>",
  emailReplyTo: process.env.EMAIL_REPLY_TO || "",
  /* Shown in every email's footer once set; leave empty until there's a real address. */
  emailPostalAddress: (process.env.EMAIL_POSTAL_ADDRESS || "").trim(),
  resendApiKey: process.env.RESEND_API_KEY || "",
  resendBaseUrl: process.env.RESEND_BASE_URL || "https://api.resend.com",
  smtpUrl: process.env.SMTP_URL || "",
  /* Where links in emails point. */
  webBaseUrl: (process.env.WEB_BASE_URL || "https://vera.app").replace(
    /\/+$/,
    "",
  ),
  paystackSecretKey: process.env.PAYSTACK_SECRET_KEY || "",
  paystackBaseUrl: process.env.PAYSTACK_BASE_URL || "https://api.paystack.co",
  paystackCallbackUrl: process.env.PAYSTACK_CALLBACK_URL || "",
  paystackDevBypass: toBoolean(
    process.env.PAYSTACK_DEV_BYPASS,
    nodeEnv !== "production",
  ),
  expoAccessToken: process.env.EXPO_ACCESS_TOKEN || "",
  walletCreditingEnabled: toBoolean(process.env.WALLET_CREDITING_ENABLED, true),
  /* Resale money is held until this long after the event ends, then paid
     to the seller's bank. */
  resalePayoutDelayHours: toNumber(process.env.RESALE_PAYOUT_DELAY_HOURS, 24),
  resalePayoutMonitorEnabled: toBoolean(
    process.env.RESALE_PAYOUT_MONITOR_ENABLED,
    nodeEnv !== "test",
  ),
  waitlistMonitorEnabled: toBoolean(process.env.WAITLIST_MONITOR_ENABLED, nodeEnv !== "test"),
  accountDeletionMonitorEnabled: toBoolean(process.env.ACCOUNT_DELETION_MONITOR_ENABLED, nodeEnv !== "test"),
  premiumExpiryMonitorEnabled: toBoolean(process.env.PREMIUM_EXPIRY_MONITOR_ENABLED, nodeEnv !== "test"),
  premiumExpiryMonitorTickMs: toNumber(process.env.PREMIUM_EXPIRY_MONITOR_TICK_MS, 60 * 60 * 1000),
  accountDeletionMonitorTickMs: toNumber(process.env.ACCOUNT_DELETION_MONITOR_TICK_MS, 60 * 60 * 1000),
  waitlistMonitorTickMs: toNumber(process.env.WAITLIST_MONITOR_TICK_MS, 2 * 60 * 1000),
  resalePayoutMonitorTickMs: toNumber(process.env.RESALE_PAYOUT_MONITOR_TICK_MS, 5 * 60 * 1000),
  walletSettlementMonitorEnabled: toBoolean(
    process.env.WALLET_SETTLEMENT_MONITOR_ENABLED,
    true,
  ),
  walletSettlementMonitorTickMs: toNumber(
    process.env.WALLET_SETTLEMENT_MONITOR_TICK_MS,
    5 * 60 * 1000,
  ),
  walletMinWithdrawalKobo: toNumber(
    process.env.WALLET_MIN_WITHDRAWAL_KOBO,
    100000,
  ),
  checkoutSessionMonitorEnabled: toBoolean(
    process.env.CHECKOUT_SESSION_MONITOR_ENABLED,
    true,
  ),
  checkoutSessionMonitorTickMs: toNumber(
    process.env.CHECKOUT_SESSION_MONITOR_TICK_MS,
    5 * 60 * 1000,
  ),  /* Vera's model. "ollama" runs a local model for development; "anthropic"
     is the Claude API, to be wired in before launch. */
  llmProvider: (process.env.LLM_PROVIDER || "ollama").trim().toLowerCase(),
  llmModel: process.env.LLM_MODEL || "qwen2.5:3b",
  ollamaBaseUrl: (process.env.OLLAMA_BASE_URL || "http://127.0.0.1:11434").replace(/\/$/, ""),
  llmTimeoutMs: toNumber(process.env.LLM_TIMEOUT_MS, 60000),
  veraDailyFreeMessages: toNumber(process.env.VERA_DAILY_FREE_MESSAGES, 15),
  veraWatchMonitorEnabled: toBoolean(process.env.VERA_WATCH_MONITOR_ENABLED, nodeEnv !== "test"),
  veraWatchMonitorTickMs: toNumber(process.env.VERA_WATCH_MONITOR_TICK_MS, 2 * 60 * 1000),
};

if (
  env.nodeEnv === "production" &&
  (!process.env.JWT_SECRET || env.jwtSecret === "vera_dev_secret_change_me")
) {
  throw new Error(
    "JWT_SECRET must be set to a strong value when NODE_ENV=production",
  );
}

if (
  env.nodeEnv === "production" &&
  (!process.env.JWT_REFRESH_SECRET ||
    env.jwtRefreshSecret === "vera_dev_refresh_secret_change_me")
) {
  throw new Error(
    "JWT_REFRESH_SECRET must be set to a strong value when NODE_ENV=production",
  );
}

module.exports = env;
