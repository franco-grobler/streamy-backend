// Seed data for the browse, watch and engage scenarios, the same in every
// run (README, "Same data in every run"). Two phases, the second once every
// video of the first is published (data.py settle between them):
//
//   content     SEED_USERS accounts (SEED_PREFIX-user-N, password
//               SEED_PASSWORD), each with a channel and SEED_VIDEOS_PER_USER
//               videos, asked to publish as soon as transcode is done
//   engagement  each account subscribes to SEED_SUBSCRIPTIONS channels,
//               rates SEED_RATINGS videos and comments on SEED_COMMENTS,
//               never its own
//
// Every choice comes from a sequence seeded by the account's number, and
// titles name the account and video, so the same settings make the same
// data in either build, whatever order the VUs finish in. Accounts and
// channels are idempotent; videos and engagement are not, so reset first
// (data.py reset).
//
//   k6 run -e SEED_PHASE=content -e SEED_USERS=200 -e SEED_VIDEOS_PER_USER=5 loadtest/seed.js
//   k6 run -e SEED_PHASE=engagement -e SEED_USERS=200 loadtest/seed.js
import exec from 'k6/execution';
import { fail, sleep } from 'k6';
import { api, expectStatus } from './lib/http.js';
import { login, register, seedHandle, seedUsername } from './lib/auth.js';
import { discover } from './lib/catalog.js';
import { ensureChannel, publish, uploadVideo } from './lib/creator.js';
import { BASE_URL, SEED_CONCURRENCY, SEED_PASSWORD, SEED_USERS, SEED_VIDEOS_PER_USER } from './lib/config.js';
import { seeded, seedOf } from './lib/random.js';
import { SEARCH_TERMS } from './lib/util.js';

const PHASE = __ENV.SEED_PHASE || 'content';
if (!['content', 'engagement'].includes(PHASE)) throw new Error(`SEED_PHASE must be content or engagement, got ${PHASE}`);

// How long to wait for transcode before giving up on publishing a video.
// The API takes a publish request for a video still in transcode and
// publishes it when it is ready, so this only bounds the 409s.
const PUBLISH_WAIT_SECONDS = parseInt(__ENV.SEED_PUBLISH_WAIT || '120', 10);
const SUBSCRIPTIONS = parseInt(__ENV.SEED_SUBSCRIPTIONS || '5', 10);
const RATINGS = parseInt(__ENV.SEED_RATINGS || '10', 10);
const COMMENTS = parseInt(__ENV.SEED_COMMENTS || '5', 10);
// How long engagement waits for every video to be published.
const PUBLISHED_WAIT_SECONDS = parseInt(__ENV.SEED_PUBLISHED_WAIT || '3600', 10);
const PHRASES = ['Great video!', 'Thanks for sharing.', 'First!', 'Very helpful, subscribed.', 'Loved the ending.'];

export const options = {
  scenarios: {
    seed: {
      executor: 'shared-iterations',
      vus: Math.min(SEED_CONCURRENCY, SEED_USERS),
      iterations: SEED_USERS,
      maxDuration: '3h',
    },
  },
  // Every request, or the builds do not start from the same data.
  thresholds: { checks: ['rate==1'] },
  setupTimeout: `${PUBLISHED_WAIT_SECONDS + 120}s`,
};

export function setup() {
  console.log(`seeding ${BASE_URL}, ${PHASE}: ${SEED_USERS} users`);
  if (PHASE !== 'engagement') return {};
  // Transcode publishes the content phase's videos as it gets to them.
  const expected = SEED_USERS * SEED_VIDEOS_PER_USER;
  const deadline = Date.now() + PUBLISHED_WAIT_SECONDS * 1000;
  for (;;) {
    const catalog = discover();
    if (catalog.videos.length === expected) return catalog;
    if (catalog.videos.length > expected || Date.now() >= deadline) {
      exec.test.abort(`found ${catalog.videos.length} public videos, expected ${expected}: seed content once, after a reset`);
    }
    console.log(`waiting for transcode: ${catalog.videos.length} of ${expected} videos published`);
    sleep(15);
  }
}

// The account a seeded video's title names: "<topic> <n>.<v>".
function owner(video) {
  const m = /(\d+)\.\d+$/.exec(video.title);
  return m ? parseInt(m[1], 10) : -1;
}

export default function (catalog) {
  const n = exec.scenario.iterationInTest;
  const username = seedUsername(n);
  const rng = seeded(seedOf(`${PHASE}:${n}`));

  if (PHASE === 'content') register(username, SEED_PASSWORD, `Seed viewer ${n}`);
  const pair = login(username, SEED_PASSWORD);
  if (!pair) fail(`cannot log in as ${username}`);
  const token = pair.access;

  if (PHASE === 'content') {
    const channelId = ensureChannel(token, seedHandle(n), `Seed channel ${n}`);
    if (!channelId) return;
    for (let v = 0; v < SEED_VIDEOS_PER_USER; v++) {
      const topic = rng.pick(SEARCH_TERMS);
      const video = uploadVideo(token, `${topic} ${n}.${v}`, [topic, 'seed']);
      if (video) publish(token, video.id, PUBLISH_WAIT_SECONDS);
    }
    return;
  }

  const others = catalog.videos.filter((v) => owner(v) !== n);
  const channels = Array.from(new Set(others.map((v) => v.channelId))).sort();

  for (const channelId of rng.sample(channels, SUBSCRIPTIONS)) {
    const res = api('PUT', `/channels/${channelId}/subscription`, { name: 'PUT /channels/{id}/subscription', token });
    expectStatus(res, 200, 'seed subscribe');
  }
  for (const video of rng.sample(others, RATINGS)) {
    const res = api('PUT', `/videos/${video.id}/rating`, {
      name: 'PUT /videos/{id}/rating',
      token,
      body: { rating: rng.next() < 0.85 ? 'like' : 'dislike' },
    });
    expectStatus(res, 200, 'seed rate');
  }
  const commented = rng.sample(others, COMMENTS);
  commented.forEach((video, i) => {
    const res = api('POST', `/videos/${video.id}/comments`, {
      name: 'POST /videos/{id}/comments',
      token,
      body: { text: `${rng.pick(PHRASES)} (seed ${n}.${i})` },
      expected: [201],
    });
    expectStatus(res, 201, 'seed comment');
  });
}
