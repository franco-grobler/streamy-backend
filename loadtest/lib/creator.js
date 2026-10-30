// What a creator does: claim a channel, upload a video in parts straight to
// the object store, and publish it. Shared by the upload scenario and seed.js.
import { sleep } from 'k6';
import { api, expectStatus, json } from './http.js';
import { putPresigned } from './storage.js';
import { UPLOAD_FILE } from './config.js';

// A real four second H.264/AAC clip, so the transcode module has something it
// can actually encode. open() runs in the init context of every script that
// imports this module.
const SAMPLE = open(import.meta.resolve(UPLOAD_FILE || '../fixtures/sample.mp4'), 'b');
const SAMPLE_TYPE = 'video/mp4';

// Claims a channel with this handle, or finds it if this account already
// claimed it (a previous run). A profile has one channel, so the handle must
// be stable per account; see handleFor. Returns the channel id, or null.
export function ensureChannel(token, handle, title) {
  const res = api('POST', '/channels', {
    name: 'POST /channels',
    token,
    body: { handle, title },
    expected: [201, 409],
  });
  expectStatus(res, [201, 409], 'create channel');
  if (res.status === 201) return (json(res) || {}).id || null;

  const existing = api('GET', `/handles/${encodeURIComponent(handle)}`, {
    name: 'GET /handles/{handle}',
    token,
  });
  expectStatus(existing, 200, 'channel by handle');
  return (json(existing) || {}).id || null;
}

// Uploads one video: create it, PUT each part to its presigned URL, complete.
// Returns the video, or null.
export function uploadVideo(token, title, tags = []) {
  const bytes = SAMPLE.byteLength;
  const created = api('POST', '/videos', {
    name: 'POST /videos',
    token,
    body: { title, tags, filename: 'sample.mp4', sizeBytes: bytes, contentType: SAMPLE_TYPE },
    expected: [201],
  });
  if (!expectStatus(created, 201, 'create video')) return null;
  const { video, upload } = json(created) || {};
  if (!video || !upload) return null;

  // The server picks the part size; an upload smaller than one part is one
  // part. Parts it did not pre-sign up front are asked for.
  const partSize = upload.partSizeBytes || bytes;
  const partCount = Math.max(1, Math.ceil(bytes / partSize));
  let parts = upload.parts || [];
  if (parts.length < partCount) {
    const numbers = [];
    for (let n = 1; n <= partCount; n++) numbers.push(n);
    const signed = api('POST', `/uploads/${upload.id}/parts`, {
      name: 'POST /uploads/{id}/parts',
      token,
      body: { partNumbers: numbers },
    });
    if (!expectStatus(signed, 200, 'sign parts')) return null;
    parts = (json(signed) || {}).parts || [];
  }

  const received = [];
  for (const part of parts.slice(0, partCount)) {
    const start = (part.partNumber - 1) * partSize;
    const chunk = SAMPLE.slice(start, Math.min(start + partSize, bytes));
    const put = putPresigned(part.url, chunk, SAMPLE_TYPE, 'PUT presigned part');
    if (!expectStatus(put, 200, 'put part')) return null;
    received.push({ partNumber: part.partNumber, etag: put.headers.Etag || put.headers.ETag });
  }

  const completed = api('POST', `/uploads/${upload.id}/complete`, {
    name: 'POST /uploads/{id}/complete',
    token,
    body: { parts: received },
  });
  if (!expectStatus(completed, 200, 'complete upload')) return null;
  return (json(completed) || {}).video || video;
}

// Publishes a video once transcoding lets it, polling for up to `waitSeconds`.
// 409 means not ready yet.
export function publish(token, videoId, waitSeconds = 0) {
  const deadline = Date.now() + waitSeconds * 1000;
  for (;;) {
    const res = api('POST', `/videos/${videoId}/publish`, {
      name: 'POST /videos/{id}/publish',
      token,
      body: { visibility: 'public' },
      expected: [200, 409],
    });
    if (res.status === 200) return true;
    if (res.status !== 409 || Date.now() >= deadline) {
      expectStatus(res, 200, 'publish');
      return false;
    }
    sleep(2);
  }
}
