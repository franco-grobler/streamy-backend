// Run-time settings, all from environment variables (k6 run -e NAME=value, or
// the Job's env in deploy/helm/streamy-loadtest). See loadtest/README.md.

function int(name, fallback) {
  const raw = __ENV[name];
  if (raw === undefined || raw === '') return fallback;
  const value = parseInt(raw, 10);
  if (Number.isNaN(value)) throw new Error(`${name} must be an integer, got ${raw}`);
  return value;
}

function bool(name, fallback) {
  const raw = __ENV[name];
  if (raw === undefined || raw === '') return fallback;
  return ['1', 'true', 'yes', 'on'].includes(raw.toLowerCase());
}

// The API, with no trailing slash.
export const BASE_URL = (__ENV.BASE_URL || 'http://localhost:8080').replace(/\/+$/, '');

// smoke, load, stress or levels; see profiles.js.
export const PROFILE = __ENV.PROFILE || 'smoke';

// What the levels' requests are made of (lib/levels.js, README "Mixes"):
// measured (the load profile's blend), youtube (public YouTube figures where
// they exist), hot (the scenario HOT made the hot path, with HOT_SHARE of all
// requests) or service (the service HOT made the hot path, the rest in the
// youtube mix; scenarios/service.js).
export const MIX = __ENV.MIX || 'measured';
export const HOT = __ENV.HOT || (MIX === 'hot' ? 'heartbeats' : '');
export const HOT_SHARE = parseFloat(__ENV.HOT_SHARE || '0.9');
if (!(HOT_SHARE > 0 && HOT_SHARE < 1)) throw new Error(`HOT_SHARE must be between 0 and 1, got ${__ENV.HOT_SHARE}`);

// The service scenario carries MIX=service's hot path, and runs only in it.
export const ALL_SCENARIOS = ['auth', 'browse', 'watch', 'heartbeats', 'engage', 'upload'].concat(
  MIX === 'service' ? ['service'] : [],
);

// Comma separated subset of ALL_SCENARIOS.
export const SCENARIOS = (__ENV.SCENARIOS || ALL_SCENARIOS.join(','))
  .split(',')
  .map((s) => s.trim())
  .filter(Boolean);

// Load shape. VUS is the peak concurrent virtual users across all VU-based
// scenarios, split by the weights in profiles.js.
export const VUS = int('VUS', 50);
export const DURATION = __ENV.DURATION || '10m';
export const RAMP = __ENV.RAMP || '2m';

// The heartbeat firehose: heartbeats per second, independent of VUS.
export const HEARTBEAT_RATE = int('HEARTBEAT_RATE', 200);

// The levels profile: a fixed total request rate per level (requests per
// second over every scenario), each reached over LEVEL_RAMP and held for
// LEVEL_HOLD. The first WARMUP of each hold is tagged warmup, so that
// analysis can leave out the autoscaler and caches settling.
export const LEVELS = (__ENV.LEVELS || '40,80,120,160,200,240').split(',').map((s) => {
  const value = parseFloat(s);
  if (!(value > 0)) throw new Error(`LEVELS must be positive request rates, got ${s}`);
  return value;
});
export const LEVEL_RAMP = __ENV.LEVEL_RAMP || '3m';
export const LEVEL_HOLD = __ENV.LEVEL_HOLD || '15m';
export const WARMUP = __ENV.WARMUP || '5m';
// Calibration (services.sh CALIBRATE=1): end a levels run once a level has
// failed this share of the requests it schedules in a hold, or k6 has
// dropped this share of a hold's iterations, rather than climb past the
// lab's ceiling (profiles.js).
// 0, the default, never ends a run early.
export const STOP_AT = parseFloat(__ENV.STOP_AT || '0');
if (!(STOP_AT >= 0 && STOP_AT < 1)) throw new Error(`STOP_AT must be between 0 and 1, got ${__ENV.STOP_AT}`);
// Which videos viewers watch, rate and comment on (lib/catalog.js): uniform,
// every video alike, or zipf, a few taking most views, as on YouTube. zipf
// by default with MIX=youtube and MIX=service. ZIPF_EXPONENT is the s in
// 1/k^s; YouTube studies put it between about 0.56 and 1 (README, "Mixes").
export const POPULARITY = __ENV.POPULARITY || (['youtube', 'service'].includes(MIX) ? 'zipf' : 'uniform');
if (!['uniform', 'zipf'].includes(POPULARITY)) throw new Error(`POPULARITY must be uniform or zipf, got ${POPULARITY}`);
export const ZIPF_EXPONENT = parseFloat(__ENV.ZIPF_EXPONENT || '0.8');

// How many times its at-rest length an iteration may take before k6 runs out
// of VUs to start the next and drops it, offering the level less than its
// rate. Near the lab's ceiling, four was not enough (levels-6). k6 only
// starts the VUs it needs, so a high cap costs nothing while latency is low.
export const MAX_VUS_FACTOR = int('MAX_VUS_FACTOR', 20);

// Watching: how long a viewer watches, and how often it reports. The server
// suggests an interval when it opens the session; that wins unless
// HEARTBEAT_INTERVAL is set.
export const WATCH_SECONDS = int('WATCH_SECONDS', PROFILE === 'smoke' ? 12 : 120);
export const HEARTBEAT_INTERVAL = int('HEARTBEAT_INTERVAL', 0);

// Accounts. Without USERNAME, VUs log in as the accounts seed.js creates,
// SEED_PREFIX-user-0 .. SEED_PREFIX-user-(SEED_USERS-1).
export const USERNAME = __ENV.USERNAME || '';
export const PASSWORD = __ENV.PASSWORD || '';
export const SEED_PREFIX = __ENV.SEED_PREFIX || 'seed';
export const SEED_USERS = int('SEED_USERS', 200);
export const SEED_PASSWORD = __ENV.SEED_PASSWORD || 'streamy-seed-password';
export const SEED_VIDEOS_PER_USER = int('SEED_VIDEOS_PER_USER', 5);
export const SEED_CONCURRENCY = int('SEED_CONCURRENCY', 4);

// Presigned URLs name the store's public endpoint, which is not always
// reachable from where k6 runs (inside the cluster, localhost:9000 is the k6
// pod). When set, e.g. to http://streamy-garage:3900, requests to presigned
// URLs are sent there instead, keeping the signed Host header.
export const STORAGE_ENDPOINT_OVERRIDE = (__ENV.STORAGE_ENDPOINT_OVERRIDE || '').replace(/\/+$/, '');

// Upload size per creator iteration. One part unless the server says
// otherwise.
export const UPLOAD_FILE = __ENV.UPLOAD_FILE || '';

// Pauses between user actions, in seconds. 0 disables them, for raw
// throughput runs.
export const THINK_TIME = parseFloat(__ENV.THINK_TIME || (PROFILE === 'smoke' ? '0.2' : '1'));

// Abort the run as soon as a threshold is crossed (stress runs).
export const ABORT_ON_FAIL = bool('ABORT_ON_FAIL', false);
