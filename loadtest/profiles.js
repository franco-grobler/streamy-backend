// Load profiles: how many VUs each scenario gets, for how long, and what
// counts as passing. Select with PROFILE=smoke|load|stress|levels.
import { DURATION, HEARTBEAT_RATE, PROFILE, RAMP, SCENARIOS, VUS, ABORT_ON_FAIL } from './lib/config.js';
import { levelsExecutor } from './lib/levels.js';

// The share of VUS each VU-based scenario gets in load and stress: the
// "Mixed" profile of docs/design/telemetry.md, weighted towards reading and
// watching as real traffic is. heartbeats is arrival-rate based, so it is
// sized by HEARTBEAT_RATE instead.
const WEIGHTS = { browse: 0.4, watch: 0.3, engage: 0.15, auth: 0.1, upload: 0.05 };

function share(name) {
  return Math.max(1, Math.round(VUS * WEIGHTS[name]));
}

function smoke(name) {
  if (name === 'heartbeats') {
    return {
      executor: 'constant-arrival-rate',
      rate: 2,
      timeUnit: '1s',
      duration: '15s',
      preAllocatedVUs: 2,
      maxVUs: 4,
    };
  }
  return { executor: 'per-vu-iterations', vus: 1, iterations: 1, maxDuration: '2m' };
}

function load(name) {
  if (name === 'heartbeats') {
    return {
      executor: 'ramping-arrival-rate',
      startRate: 0,
      timeUnit: '1s',
      preAllocatedVUs: Math.max(10, Math.ceil(HEARTBEAT_RATE / 20)),
      maxVUs: Math.max(50, HEARTBEAT_RATE),
      stages: [
        { target: HEARTBEAT_RATE, duration: RAMP },
        { target: HEARTBEAT_RATE, duration: DURATION },
        { target: 0, duration: '30s' },
      ],
    };
  }
  return {
    executor: 'ramping-vus',
    startVUs: 0,
    stages: [
      { target: share(name), duration: RAMP },
      { target: share(name), duration: DURATION },
      { target: 0, duration: '30s' },
    ],
    gracefulRampDown: '30s',
  };
}

// Steps up to four times the load target, holding each step, to find where
// latency or errors break the thresholds.
function stress(name) {
  const steps = [1, 2, 3, 4];
  if (name === 'heartbeats') {
    return {
      executor: 'ramping-arrival-rate',
      startRate: 0,
      timeUnit: '1s',
      preAllocatedVUs: Math.max(20, Math.ceil(HEARTBEAT_RATE / 10)),
      maxVUs: Math.max(200, HEARTBEAT_RATE * 4),
      stages: steps.flatMap((n) => [
        { target: HEARTBEAT_RATE * n, duration: RAMP },
        { target: HEARTBEAT_RATE * n, duration: DURATION },
      ]).concat([{ target: 0, duration: '1m' }]),
    };
  }
  return {
    executor: 'ramping-vus',
    startVUs: 0,
    stages: steps.flatMap((n) => [
      { target: share(name) * n, duration: RAMP },
      { target: share(name) * n, duration: DURATION },
    ]).concat([{ target: 0, duration: '1m' }]),
    gracefulRampDown: '30s',
  };
}

// Fixed total request rates (LEVELS), each held for LEVEL_HOLD, for cost
// curves: every scenario at an arrival rate, so the offered load does not
// depend on how fast the build answers (lib/levels.js). The thresholds below
// judge the whole run, across every level; each level is judged on its own
// steady state afterwards (loadtest/analysis), so a run whose top level
// breaks a budget still exits non-zero.
function levels(name) {
  return levelsExecutor(name);
}

const SHAPES = { smoke, load, stress, levels };

// Latency budgets per endpoint, by route template (the `name` tag). The
// heartbeat budget is the tightest: it must return 202 without touching the
// database (docs/design/playback.md).
const LATENCY = {
  'POST /playback/sessions/{id}/heartbeat': ['p(95)<50', 'p(99)<150'],
  'GET /playback/{videoId}': ['p(95)<200', 'p(99)<500'],
  'POST /playback/sessions': ['p(95)<200'],
  'GET /feed/home': ['p(95)<400'],
  'GET /feed/trending': ['p(95)<300'],
  'GET /videos': ['p(95)<300'],
  'GET /videos/{id}': ['p(95)<200'],
  'GET /search': ['p(95)<400'],
  'PUT /videos/{id}/rating': ['p(95)<300'],
  'POST /videos/{id}/comments': ['p(95)<400'],
  // Argon2id is deliberately slow.
  'POST /auth/token': ['p(95)<1000'],
  'POST /users': ['p(95)<1500'],
  'POST /auth/token/refresh': ['p(95)<300'],
  'POST /uploads/{id}/complete': ['p(95)<1000'],
};

// Playback routes that wait on the live session store, and so send
// Server-Timing.
const LIVE_ROUTES = [
  'POST /playback/sessions',
  'POST /playback/sessions/{id}/heartbeat',
  'DELETE /playback/sessions/{id}',
];

function thresholds() {
  const out = {
    // Load and stress hold the error budget; smoke only proves that each
    // path works end to end, and fails on any check.
    http_req_failed: [{ threshold: PROFILE === 'smoke' ? 'rate<0.05' : 'rate<0.01', abortOnFail: ABORT_ON_FAIL }],
    checks: [{ threshold: PROFILE === 'smoke' ? 'rate==1' : 'rate>0.99', abortOnFail: ABORT_ON_FAIL }],
  };
  for (const [name, limits] of Object.entries(LATENCY)) {
    out[`http_req_duration{name:${name}}`] = limits.map((threshold) => ({ threshold, abortOnFail: ABORT_ON_FAIL }));
  }
  // The live store's share of the playback routes that use it, and what is
  // left without it (lib/http.js). k6 prints a tagged sub-metric only when a
  // threshold names it, and only the statistics the threshold names, so
  // these always-true thresholds are what put the split in the summary; they
  // judge nothing.
  for (const name of LIVE_ROUTES) {
    for (const metric of ['streamy_live_store_duration', 'streamy_req_duration_excluding_live']) {
      out[`${metric}{name:${name}}`] = ['avg>=0', 'med>=0', 'p(95)>=0', 'p(99)>=0'];
    }
  }
  return out;
}

export function options() {
  const shape = SHAPES[PROFILE];
  if (!shape) throw new Error(`PROFILE must be one of ${Object.keys(SHAPES).join(', ')}, got ${PROFILE}`);

  const scenarios = {};
  for (const name of SCENARIOS) {
    scenarios[name] = { ...shape(name), exec: name, tags: { scenario_group: name } };
  }

  return {
    scenarios,
    thresholds: thresholds(),
    setupTimeout: '2m',
    // Trend stats reported at the end, and the percentiles the thresholds use.
    summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
    tags: { profile: PROFILE, architecture: __ENV.ARCHITECTURE || 'monolith', run_id: __ENV.RUN_ID || '' },
  };
}
