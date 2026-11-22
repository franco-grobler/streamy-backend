// The heartbeat firehose, at a fixed arrival rate (HEARTBEAT_RATE per
// second) independent of how long requests take. This is the load that
// decides whether the event path keeps up (docs/design/playback.md and
// inter-module-communication.md): every heartbeat is accepted with 202 and
// published as streamy.playback.heartbeat.recorded.
//
// Each VU holds one open session and reports on it repeatedly, opening a new
// one every SESSION_LENGTH heartbeats, as a population of viewers would.
import { openSession, heartbeat } from './watch.js';
import { pickVideo } from '../lib/catalog.js';
import { pick, uuid } from '../lib/util.js';

export const SESSION_LENGTH = 60;

const viewer = { session: null, position: 0, count: 0, clientId: null, quality: null };

export function heartbeats(catalog) {
  if (!catalog.videos.length) return;

  if (!viewer.session || viewer.count >= SESSION_LENGTH) {
    viewer.clientId = uuid();
    viewer.session = openSession(pickVideo(catalog.videos).id, null, viewer.clientId);
    viewer.position = 0;
    viewer.count = 0;
    viewer.quality = pick(['360p', '480p', '720p']);
    if (!viewer.session) return;
  }

  viewer.position += viewer.session.heartbeatIntervalSeconds || 10;
  viewer.count += 1;
  const res = heartbeat(viewer.session.id, null, viewer.position, viewer.quality);
  // A session the server no longer knows (restart, expiry) is replaced.
  if (res.status === 404) viewer.session = null;
}
