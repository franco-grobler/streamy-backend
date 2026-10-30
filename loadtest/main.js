// Streamy load test. Every scenario, selected with SCENARIOS, shaped by
// PROFILE. See loadtest/README.md.
//
//   k6 run -e PROFILE=smoke loadtest/main.js
//   k6 run -e PROFILE=load -e VUS=200 -e HEARTBEAT_RATE=1000 loadtest/main.js
import exec from 'k6/execution';
import { ALL_SCENARIOS, BASE_URL, SCENARIOS, SEED_PASSWORD, SEED_USERS, USERNAME } from './lib/config.js';
import { login, seedUsername } from './lib/auth.js';
import { discover } from './lib/catalog.js';
import { options as buildOptions } from './profiles.js';

for (const name of SCENARIOS) {
  if (!ALL_SCENARIOS.includes(name)) {
    throw new Error(`unknown scenario ${name}; choose from ${ALL_SCENARIOS.join(', ')}`);
  }
}

export const options = buildOptions();

export { auth } from './scenarios/auth.js';
export { browse } from './scenarios/browse.js';
export { watch } from './scenarios/watch.js';
export { heartbeats } from './scenarios/heartbeats.js';
export { engage } from './scenarios/engage.js';
export { upload } from './scenarios/upload.js';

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
