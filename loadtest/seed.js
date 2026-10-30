// Seed data for the browse, watch and engage scenarios: SEED_USERS accounts
// (SEED_PREFIX-user-N, password SEED_PASSWORD), each with a channel and
// SEED_VIDEOS_PER_USER published videos. Idempotent for accounts and
// channels; each run uploads further videos.
//
//   k6 run -e SEED_USERS=20 -e SEED_VIDEOS_PER_USER=3 loadtest/seed.js
import exec from 'k6/execution';
import { fail } from 'k6';
import { login, register, seedHandle, seedUsername } from './lib/auth.js';
import { ensureChannel, publish, uploadVideo } from './lib/creator.js';
import { BASE_URL, SEED_CONCURRENCY, SEED_PASSWORD, SEED_USERS, SEED_VIDEOS_PER_USER } from './lib/config.js';
import { pick, SEARCH_TERMS } from './lib/util.js';

// How long to wait for transcode before giving up on publishing a video.
const PUBLISH_WAIT_SECONDS = parseInt(__ENV.SEED_PUBLISH_WAIT || '120', 10);

export const options = {
  scenarios: {
    seed: {
      executor: 'shared-iterations',
      vus: Math.min(SEED_CONCURRENCY, SEED_USERS),
      iterations: SEED_USERS,
      maxDuration: '30m',
    },
  },
  thresholds: { checks: ['rate>0.95'] },
};

export function setup() {
  console.log(`seeding ${BASE_URL}: ${SEED_USERS} users x ${SEED_VIDEOS_PER_USER} videos`);
}

export default function () {
  const n = exec.scenario.iterationInTest;
  const username = seedUsername(n);

  register(username, SEED_PASSWORD, `Seed viewer ${n}`);
  const pair = login(username, SEED_PASSWORD);
  if (!pair) fail(`cannot log in as ${username}`);

  const channelId = ensureChannel(pair.access, seedHandle(n), `Seed channel ${n}`);
  if (!channelId) return;

  for (let v = 0; v < SEED_VIDEOS_PER_USER; v++) {
    const topic = pick(SEARCH_TERMS);
    const video = uploadVideo(pair.access, `${topic} ${n}.${v}`, [topic, 'seed']);
    if (video) publish(pair.access, video.id, PUBLISH_WAIT_SECONDS);
  }
}
