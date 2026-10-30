// A creator uploading: their channel (claimed once per VU), a new video in
// parts direct to the object store via presigned URLs, then publishing it.
// Long-running and asynchronous: publishing waits on transcode
// (docs/design/telemetry.md, "Publish").
import { group } from 'k6';
import exec from 'k6/execution';
import { accessToken, credentialsForVU, handleFor } from '../lib/auth.js';
import { ensureChannel, publish, uploadVideo } from '../lib/creator.js';
import { think } from '../lib/util.js';

const creator = { channelId: null };

export function upload() {
  const token = accessToken();

  if (!creator.channelId) {
    group('channel', () => {
      const credentials = credentialsForVU();
      creator.channelId = ensureChannel(token, handleFor(credentials), `${credentials.username}'s channel`);
    });
    if (!creator.channelId) return;
  }

  let video = null;
  group('upload', () => {
    video = uploadVideo(token, `k6 upload ${exec.vu.idInTest}-${exec.vu.iterationInScenario}`, ['k6', 'loadtest']);
  });
  if (!video) return;
  think(2);

  group('publish', () => {
    // Not waiting on transcode here: the next iteration is the next upload.
    // A 409 (still processing) is an expected outcome.
    publish(token, video.id, 0);
  });
}
