// Watching a video: the playback descriptor, the signed manifest, a session,
// then a heartbeat every few seconds for WATCH_SECONDS, then ending the
// session. One VU is one viewer, so heartbeats per second here is roughly
// VUs / interval; the `heartbeats` scenario drives the firehose directly.
import { group, sleep } from 'k6';
import { api, expectStatus, json } from '../lib/http.js';
import { maybeToken } from '../lib/auth.js';
import { getPresigned } from '../lib/storage.js';
import { HEARTBEAT_INTERVAL, WATCH_SECONDS } from '../lib/config.js';
import { pickVideo } from '../lib/catalog.js';
import { pick, uuid } from '../lib/util.js';

const QUALITIES = ['240p', '360p', '480p', '720p'];

export function openSession(videoId, token, clientId) {
  const res = api('POST', '/playback/sessions', {
    name: 'POST /playback/sessions',
    token,
    body: { videoId, clientId, device: pick(['web', 'mobile', 'tv']), startPositionSeconds: 0 },
    expected: [201],
  });
  if (!expectStatus(res, 201, 'open session')) return null;
  return json(res);
}

export function heartbeat(sessionId, token, position, quality) {
  const res = api('POST', `/playback/sessions/${sessionId}/heartbeat`, {
    name: 'POST /playback/sessions/{id}/heartbeat',
    token,
    body: {
      positionSeconds: position,
      playbackRate: 1,
      quality,
      buffering: Math.random() < 0.02,
      paused: false,
      droppedFrames: Math.random() < 0.1 ? 1 : 0,
    },
    expected: [202],
  });
  expectStatus(res, 202, 'heartbeat');
  return res;
}

export function watch(catalog) {
  if (!catalog.videos.length) return;
  const video = pickVideo(catalog.videos);
  const token = maybeToken(0.5);
  const clientId = uuid();

  let descriptor = null;
  group('start playback', () => {
    const res = api('GET', `/playback/${video.id}`, { name: 'GET /playback/{videoId}', token });
    if (expectStatus(res, 200, 'playback')) descriptor = json(res);

    // The signed master manifest, as the player fetches it next.
    if (descriptor && descriptor.hlsManifestUrl) {
      const manifest = descriptor.hlsManifestUrl.startsWith('http')
        ? getPresigned(descriptor.hlsManifestUrl, 'GET hls manifest')
        : api('GET', descriptor.hlsManifestUrl, { name: 'GET /playback/{videoId}/manifest.m3u8', token });
      expectStatus(manifest, 200, 'hls manifest');
    } else {
      const manifest = api('GET', `/playback/${video.id}/manifest.m3u8`, {
        name: 'GET /playback/{videoId}/manifest.m3u8',
        token,
      });
      expectStatus(manifest, 200, 'hls manifest');
    }
  });

  const session = openSession(video.id, token, clientId);
  if (!session) return;

  const interval = HEARTBEAT_INTERVAL || session.heartbeatIntervalSeconds || 10;
  const quality = pick(QUALITIES);
  const duration = Math.min(WATCH_SECONDS, (descriptor && descriptor.durationSeconds) || WATCH_SECONDS);

  group('heartbeats', () => {
    for (let position = 0; position < duration; position += interval) {
      sleep(interval);
      heartbeat(session.id, token, position + interval, quality);
    }
  });

  if (token) {
    const res = api('PUT', `/playback/${video.id}/position`, {
      name: 'PUT /playback/{videoId}/position',
      token,
      body: { positionSeconds: duration },
    });
    expectStatus(res, 200, 'resume position');
  }

  const end = api('DELETE', `/playback/sessions/${session.id}`, {
    name: 'DELETE /playback/sessions/{id}',
    token,
    expected: [204],
  });
  expectStatus(end, 204, 'end session');
}
