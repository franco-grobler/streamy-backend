// The levels profile: fixed request rates, held long enough to read cost and
// latency at each one (profiles.js, PROFILE=levels). The load is open: k6
// starts iterations at a set rate whatever the server's latency, so both
// builds are offered exactly the same requests per second, and a level's
// cost can be compared between them.
import exec from 'k6/execution';
import {
  HOT,
  HOT_SHARE,
  LEVEL_HOLD,
  LEVEL_RAMP,
  LEVELS,
  MAX_VUS_FACTOR,
  MIX,
  PROFILE,
  SCENARIOS,
  WARMUP,
} from './config.js';
import { SESSION_LENGTH } from '../scenarios/heartbeats.js';
import { SERVICE_REQUESTS } from '../scenarios/service.js';

// MIX=measured: each scenario's share of all requests, the blend of the load
// profile as measured in run monolith-load-3 (2026-11-16). That blend follows
// the load profile's own weights (profiles.js), not any record of real use.
const MEASURED_MIX = {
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
const MEASURED_REQUESTS = {
  heartbeats: 1.017,
  browse: 13.49,
  engage: 5.61,
  auth: 5.0,
  watch: 5.53,
  upload: 4.02,
};
// MIX=youtube: per video view, how often viewers do everything else, from
// public YouTube figures where there are any (README, "Mixes"). How much a
// viewer watches and browses per view has no public source, so heartbeats,
// watch and browse keep the measured mix's proportions to each other.
export const YOUTUBE_PER_VIEW = {
  // About 3,000 views per upload: 4 billion views and 60 hours uploaded a
  // day (YouTube, 2012), at a few minutes a video.
  upload: 1 / 3000,
  // Likes and dislikes, and comments, over all views of the 6,348 videos in
  // Kaggle's "Trending YouTube Video Statistics" (US, Nov 2017 to Jun 2018):
  // 0.0302 and 0.0034.
  rating: 0.03,
  comment: 0.0034,
  // Subscriptions per view: no public source; an assumption.
  subscription: 0.002,
  // Sign-ups per view: no public source; an assumption.
  auth: 0.001,
};

// The youtube mix, alone or as the service mix's background.
const YOUTUBE = MIX === 'youtube' || MIX === 'service';

// Of the engage iterations (one rating each), the share that go on to
// comment and to subscribe (scenarios/engage.js): every one in the measured
// and hot mixes, YOUTUBE_PER_VIEW's ratios in the youtube and service mixes.
export const COMMENT_CHANCE = YOUTUBE ? YOUTUBE_PER_VIEW.comment / YOUTUBE_PER_VIEW.rating : 1;
export const SUBSCRIBE_CHANCE = YOUTUBE ? YOUTUBE_PER_VIEW.subscription / YOUTUBE_PER_VIEW.rating : 1;

// An engage iteration's requests: a rating and a tenth undone; a comment, the
// list and a third liked; a subscription, the list and a fifth undone.
const ENGAGE_REQUESTS = 1.1 + COMMENT_CHANCE * 2.3 + SUBSCRIBE_CHANCE * 2.2;

function normalised(weights) {
  const total = Object.values(weights).reduce((a, b) => a + b, 0);
  return Object.fromEntries(Object.entries(weights).map(([name, w]) => [name, w / total]));
}

// The youtube mix from YOUTUBE_PER_VIEW. A view is a watch iteration or a
// heartbeat session (SESSION_LENGTH heartbeats).
function youtubeMix() {
  const it = Object.fromEntries(Object.keys(MEASURED_MIX).map((n) => [n, MEASURED_MIX[n] / MEASURED_REQUESTS[n]]));
  const views = it.heartbeats / SESSION_LENGTH + it.watch;
  const perView = {
    heartbeats: it.heartbeats / views,
    watch: it.watch / views,
    browse: it.browse / views,
    engage: YOUTUBE_PER_VIEW.rating,
    auth: YOUTUBE_PER_VIEW.auth,
    upload: YOUTUBE_PER_VIEW.upload,
  };
  return normalised(Object.fromEntries(Object.entries(perView).map(([n, k]) => [n, k * REQUESTS_PER_ITERATION[n]])));
}

// MIX=hot: HOT takes HOT_SHARE of all requests, the others the rest in the
// measured mix's proportions to each other.
function hotMix() {
  if (!(HOT in MEASURED_MIX)) throw new Error(`HOT must be one of ${Object.keys(MEASURED_MIX).join(', ')}, got ${HOT}`);
  const rest = 1 - MEASURED_MIX[HOT];
  return Object.fromEntries(
    Object.entries(MEASURED_MIX).map(([n, share]) => [n, n === HOT ? HOT_SHARE : (share * (1 - HOT_SHARE)) / rest]),
  );
}

// MIX=service: the service HOT takes HOT_SHARE of all requests, through the
// service scenario; the rest is the youtube mix, as background.
function serviceMix() {
  const services = Object.keys(SERVICE_REQUESTS);
  if (!services.includes(HOT)) throw new Error(`HOT must be one of ${services.join(', ')}, got ${HOT}`);
  const background = youtubeMix();
  return {
    ...Object.fromEntries(Object.entries(background).map(([n, share]) => [n, share * (1 - HOT_SHARE)])),
    service: HOT_SHARE,
  };
}

export const REQUESTS_PER_ITERATION = {
  ...MEASURED_REQUESTS,
  ...(YOUTUBE ? { engage: ENGAGE_REQUESTS } : {}),
  ...(MIX === 'service' ? { service: SERVICE_REQUESTS[HOT] } : {}),
};

const MIXES = { measured: () => MEASURED_MIX, youtube: youtubeMix, hot: hotMix, service: serviceMix };
if (!MIXES[MIX]) throw new Error(`MIX must be one of ${Object.keys(MIXES).join(', ')}, got ${MIX}`);

// Each scenario's share of all requests.
export const REQUEST_MIX = MIXES[MIX]();

const ITERATION_SECONDS = {
  heartbeats: 0.1,
  browse: 5.5,
  engage: 3.1,
  auth: 2.3,
  watch: 12.1,
  upload: 3.4,
  // Not measured: a service iteration's few requests, back to back, with
  // room for a login's Argon2id.
  service: 1.0,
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

function perSecond(name, requestsPerSecond) {
  return (requestsPerSecond * REQUEST_MIX[name]) / REQUESTS_PER_ITERATION[name];
}

// The seconds in a scenario's time unit: a minute, so that the smallest
// scenarios at the lowest levels still round to a rate that is not zero, or
// an hour for one that does not start an iteration a minute even then (the
// youtube mix's uploads and sign-ups).
export function unitSeconds(name) {
  return perSecond(name, Math.min(...LEVELS)) * 60 >= 1 ? 60 : 3600;
}

// Iterations per time unit for a scenario at a total request rate.
export function iterationsPerUnit(name, requestsPerSecond) {
  return Math.max(1, Math.round(perSecond(name, requestsPerSecond) * unitSeconds(name)));
}

// Iterations a second over every scenario that runs, at a total request
// rate.
export function iterationsPerSecond(requestsPerSecond) {
  return SCENARIOS.reduce((sum, name) => sum + iterationsPerUnit(name, requestsPerSecond) / unitSeconds(name), 0);
}

// The ramping-arrival-rate executor for a scenario: ramp to each level, hold
// it, then stop.
export function levelsExecutor(name) {
  const stages = LEVELS.flatMap((rps) => [
    { target: iterationsPerUnit(name, rps), duration: LEVEL_RAMP },
    { target: iterationsPerUnit(name, rps), duration: LEVEL_HOLD },
  ]).concat([{ target: 0, duration: '1m' }]);

  const peak = iterationsPerUnit(name, Math.max(...LEVELS)) / unitSeconds(name);
  const inFlight = peak * ITERATION_SECONDS[name];
  return {
    executor: 'ramping-arrival-rate',
    startRate: 0,
    timeUnit: unitSeconds(name) === 60 ? '1m' : '1h',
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
