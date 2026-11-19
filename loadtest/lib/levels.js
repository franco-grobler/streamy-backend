// The levels profile: fixed request rates, held long enough to read cost and
// latency at each one (profiles.js, PROFILE=levels). The load is open: k6
// starts iterations at a set rate whatever the server's latency, so both
// builds are offered exactly the same requests per second, and a level's
// cost can be compared between them.
import exec from 'k6/execution';
import { LEVEL_HOLD, LEVEL_RAMP, LEVELS, MAX_VUS_FACTOR, PROFILE, WARMUP } from './config.js';

// Each scenario's share of all requests, the blend of the load profile as
// measured in run monolith-load-3 (2026-11-16): heartbeats dominate, as they
// do in real viewing.
export const REQUEST_MIX = {
  heartbeats: 0.648,
  browse: 0.195,
  engage: 0.065,
  auth: 0.048,
  watch: 0.025,
  upload: 0.019,
};

// Requests one iteration makes, and how long one takes at p95, both measured
// in monolith-load-3. The first turns a request rate into an iteration rate;
// they are properties of the scripts, not the server, so they hold for both
// builds. The second sizes the VU pool: an arrival-rate executor needs a VU
// free for every iteration in flight.
export const REQUESTS_PER_ITERATION = {
  heartbeats: 1.017,
  browse: 13.49,
  engage: 5.61,
  auth: 5.0,
  watch: 5.53,
  upload: 4.02,
};
const ITERATION_SECONDS = {
  heartbeats: 0.1,
  browse: 5.5,
  engage: 3.1,
  auth: 2.3,
  watch: 12.1,
  upload: 3.4,
};

// k6 duration strings (1h30m, 15m, 90s, 500ms) in milliseconds.
export function durationMs(text) {
  const units = { h: 3600000, m: 60000, s: 1000, ms: 1 };
  let total = 0;
  let rest = text;
  const part = /^(\d+(?:\.\d+)?)(ms|h|m|s)/;
  while (rest.length) {
    const m = part.exec(rest);
    if (!m) throw new Error(`not a duration: ${text}`);
    total += parseFloat(m[1]) * units[m[2]];
    rest = rest.slice(m[0].length);
  }
  return total;
}

// Iterations per minute for a scenario at a total request rate. Per minute,
// so that the smallest scenarios at the lowest levels still round to a
// rate that is not zero.
export function iterationsPerMinute(name, requestsPerSecond) {
  const perSecond = (requestsPerSecond * REQUEST_MIX[name]) / REQUESTS_PER_ITERATION[name];
  return Math.max(1, Math.round(perSecond * 60));
}

// The ramping-arrival-rate executor for a scenario: ramp to each level, hold
// it, then stop.
export function levelsExecutor(name) {
  const stages = LEVELS.flatMap((rps) => [
    { target: iterationsPerMinute(name, rps), duration: LEVEL_RAMP },
    { target: iterationsPerMinute(name, rps), duration: LEVEL_HOLD },
  ]).concat([{ target: 0, duration: '1m' }]);

  const peak = iterationsPerMinute(name, Math.max(...LEVELS)) / 60;
  const inFlight = peak * ITERATION_SECONDS[name];
  return {
    executor: 'ramping-arrival-rate',
    startRate: 0,
    timeUnit: '1m',
    // Room for iterations to take MAX_VUS_FACTOR times as long as they did
    // at rest before k6 has to drop any (dropped_iterations). Only the
    // preallocated VUs start with the test; k6 adds the rest as needed.
    preAllocatedVUs: Math.ceil(inFlight * 1.5) + 2,
    maxVUs: Math.ceil(inFlight * MAX_VUS_FACTOR) + 10,
    stages,
  };
}

// Where a moment falls in the schedule: the level being offered, and the
// phase of it. ms is time since the scenario started.
export function phaseAt(ms) {
  const ramp = durationMs(LEVEL_RAMP);
  const hold = durationMs(LEVEL_HOLD);
  const warmup = Math.min(durationMs(WARMUP), hold);
  let start = 0;
  for (const rps of LEVELS) {
    if (ms < start + ramp) return { level: rps, phase: 'ramp' };
    if (ms < start + ramp + warmup) return { level: rps, phase: 'warmup' };
    if (ms < start + ramp + hold) return { level: rps, phase: 'steady' };
    start += ramp + hold;
  }
  return { level: LEVELS[LEVELS.length - 1], phase: 'rampdown' };
}

// Tags the VU's next requests with the level and phase it is running in, so
// that analysis can keep the steady part of each hold
// (loadtest/analysis/export_runs.py). An iteration keeps the tags it
// started with; the warmup window absorbs those that straddle a boundary.
export function tagLevel() {
  if (PROFILE !== 'levels') return;
  const { level, phase } = phaseAt(Date.now() - exec.scenario.startTime);
  exec.vu.metrics.tags.level = String(level);
  exec.vu.metrics.tags.phase = phase;
}
