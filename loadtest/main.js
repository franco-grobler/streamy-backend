// Streamy load test. Every scenario, selected with SCENARIOS, shaped by
// PROFILE. See loadtest/README.md.
//
//   k6 run -e PROFILE=smoke loadtest/main.js
//   k6 run -e PROFILE=load -e VUS=200 -e HEARTBEAT_RATE=1000 loadtest/main.js
//   k6 run -e PROFILE=levels -e LEVELS=40,80,120 loadtest/main.js
import exec from 'k6/execution';
import { ALL_SCENARIOS, BASE_URL, HOT, SCENARIOS, SEED_PASSWORD, SEED_USERS, USERNAME } from './lib/config.js';
import { login, seedUsername } from './lib/auth.js';
import { discover } from './lib/catalog.js';
import { tagLevel } from './lib/levels.js';
import { options as buildOptions } from './profiles.js';
import { auth as authScenario } from './scenarios/auth.js';
import { browse as browseScenario } from './scenarios/browse.js';
import { watch as watchScenario } from './scenarios/watch.js';
import { heartbeats as heartbeatsScenario } from './scenarios/heartbeats.js';
import { engage as engageScenario } from './scenarios/engage.js';
import { upload as uploadScenario } from './scenarios/upload.js';
import { service as serviceScenario } from './scenarios/service.js';

for (const name of SCENARIOS) {
  if (!ALL_SCENARIOS.includes(name)) {
    throw new Error(`unknown scenario ${name}; choose from ${ALL_SCENARIOS.join(', ')}`);
  }
}

export const options = buildOptions();

// Each scenario, its iterations tagged with the level and phase they run in
// under PROFILE=levels (a no-op otherwise).
export function auth(data) {
  tagLevel();
  return authScenario(data);
}
export function browse(data) {
  tagLevel();
  return browseScenario(data);
}
export function watch(data) {
  tagLevel();
  return watchScenario(data);
}
export function heartbeats(data) {
  tagLevel();
  return heartbeatsScenario(data);
}
export function engage(data) {
  tagLevel();
  return engageScenario(data);
}
export function upload(data) {
  tagLevel();
  return uploadScenario(data);
}
export function service(data) {
  tagLevel();
  return serviceScenario(data, HOT);
}

// Runs once, before any VU: checks the seeded accounts exist, then finds the
// videos to browse and watch.
export function setup() {
  console.log(`target ${BASE_URL}; scenarios ${SCENARIOS.join(', ')}`);

  // VUs act as seed accounts 0..SEED_USERS-1. If the last one cannot log in,
  // the seed was smaller than SEED_USERS, and every VU mapped past it would
  // fail its login on every iteration, each failure costing the server a
  // full password comparison: the run would measure the misconfiguration.
  if (!USERNAME) {
    const last = seedUsername(SEED_USERS - 1);
    if (!login(last, SEED_PASSWORD)) {
      exec.test.abort(
        `cannot log in as ${last}: seed at least SEED_USERS=${SEED_USERS} accounts ` +
          `(just seed ${SEED_USERS}), or pass a SEED_USERS matching the seed`,
      );
    }
  }

  return discover();
}
