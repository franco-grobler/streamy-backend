// Engaging: rating, commenting and subscribing, as a signed-in viewer.
// Write-heavy and fan-out-heavy: each write is an event several modules
// consume (docs/design/telemetry.md, "Engage").
import { group } from 'k6';
import { api, expectStatus, json } from '../lib/http.js';
import { accessToken } from '../lib/auth.js';
import { pickVideo } from '../lib/catalog.js';
import { COMMENT_CHANCE, SUBSCRIBE_CHANCE } from '../lib/levels.js';
import { pick, randomHex, think } from '../lib/util.js';

const PHRASES = ['Great video!', 'Thanks for sharing.', 'First!', 'Very helpful, subscribed.', 'Loved the ending.'];

export function engage(catalog) {
  if (!catalog.videos.length) return;
  const token = accessToken();
  const video = pickVideo(catalog.videos);

  group('rate', () => {
    const res = api('PUT', `/videos/${video.id}/rating`, {
      name: 'PUT /videos/{id}/rating',
      token,
      body: { rating: Math.random() < 0.85 ? 'like' : 'dislike' },
    });
    expectStatus(res, 200, 'rate video');
    if (Math.random() < 0.1) {
      const undo = api('DELETE', `/videos/${video.id}/rating`, { name: 'DELETE /videos/{id}/rating', token });
      expectStatus(undo, 200, 'unrate video');
    }
  });
  think();

  // In the youtube mix few ratings come with a comment or a subscription,
  // each drawn on its own (lib/levels.js); otherwise every one does.
  const commenting = Math.random() < COMMENT_CHANCE;
  if (commenting) group('comment', () => {
    const created = api('POST', `/videos/${video.id}/comments`, {
      name: 'POST /videos/{id}/comments',
      token,
      body: { text: `${pick(PHRASES)} (${randomHex(6)})` },
      expected: [201],
    });
    expectStatus(created, 201, 'comment');
    const list = api('GET', `/videos/${video.id}/comments`, { name: 'GET /videos/{id}/comments', token, query: { limit: 20 } });
    expectStatus(list, 200, 'list comments');

    const comment = json(created);
    if (comment && comment.id && Math.random() < 0.3) {
      const liked = api('PUT', `/comments/${comment.id}/rating`, {
        name: 'PUT /comments/{id}/rating',
        token,
        body: { rating: 'like' },
      });
      expectStatus(liked, 200, 'rate comment');
    }
  });
  if (commenting) think();

  if (!video.channelId || Math.random() >= SUBSCRIBE_CHANCE) return;
  group('subscribe', () => {
    const sub = api('PUT', `/channels/${video.channelId}/subscription`, { name: 'PUT /channels/{id}/subscription', token });
    expectStatus(sub, 200, 'subscribe');
    const mine = api('GET', '/users/me/subscriptions', { name: 'GET /users/me/subscriptions', token, query: { limit: 20 } });
    expectStatus(mine, 200, 'my subscriptions');
    if (Math.random() < 0.2) {
      const unsub = api('DELETE', `/channels/${video.channelId}/subscription`, {
        name: 'DELETE /channels/{id}/subscription',
        token,
        expected: [204],
      });
      expectStatus(unsub, 204, 'unsubscribe');
    }
  });
}
