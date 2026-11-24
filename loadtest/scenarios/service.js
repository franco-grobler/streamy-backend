// One service made the hot path (MIX=service, HOT=<service>): an iteration
// is a fixed set of requests to that service's own endpoints, the routes
// the gateway sends to it (internal/gateway/routes.gen.go), as a client of
// that part of the site would make them. With HOT_SHARE of all requests on
// one service, the micro-services build can scale that service alone, where
// the monolith has to scale every module with it: the case independent
// scaling is argued for (README, "Mixes").
//
// Each iteration makes the same number of requests (SERVICE_REQUESTS), so
// the mix's shares hold exactly. A few are made once per VU and kept: the
// VU's own channel, and the playlist it adds to. There are no pauses: the
// load is open, so pauses would change only how many VUs are busy.
//
// recommendations, transcode and the gateway have no hot path of their own.
// recommendations serves viewers only through feed (its own routes are an
// operator's, but for a viewer's signals), so HOT=feed loads it; transcode
// is reached only by uploading, which at 200 req/s would ask for far more
// transcodes than the lab can run; every request crosses the gateway.
import { group } from 'k6';
import exec from 'k6/execution';
import { api, expectStatus, json } from '../lib/http.js';
import { accessToken, credentialsForVU, login, refresh, seedHandle } from '../lib/auth.js';
import { pickVideo } from '../lib/catalog.js';
import { SEED_USERS } from '../lib/config.js';
import { pick, randomHex, SEARCH_TERMS } from '../lib/util.js';
import { heartbeat, openSession } from './watch.js';

// Requests per iteration, per service.
export const SERVICE_REQUESTS = {
  auth: 6,
  users: 6,
  video: 6,
  playback: 8,
  comments: 6,
  engagement: 7,
  feed: 4,
  search: 4,
  playlists: 7,
  notifications: 5,
  analytics: 6,
};

// VU-local: what an iteration finds once and keeps.
const mine = { channelId: null, videos: null, playlistId: null };

// The VU's own channel, and its videos in the catalogue: the analytics a
// creator reads are their own.
function ownChannel(token, catalog) {
  if (!mine.channelId) {
    const res = api('GET', '/users/me/channel', { name: 'GET /users/me/channel', token });
    if (!expectStatus(res, 200, 'own channel')) return null;
    mine.channelId = (json(res) || {}).id || null;
    mine.videos = catalog.videos.filter((v) => v.channelId === mine.channelId);
  }
  return mine.channelId;
}

// Signing in, staying signed in and verifying tokens: a login (Argon2id),
// the refreshes that keep a session alive, and the key set every service
// verifies against.
function auth() {
  const { username, password } = credentialsForVU();
  let pair = null;
  group('login', () => {
    pair = login(username, password);
  });
  if (!pair) return;
  group('refresh', () => {
    for (let i = 0; i < 4; i++) {
      const renewed = refresh(pair.refresh);
      if (renewed) pair = renewed;
    }
  });
  group('key set', () => {
    const res = api('GET', '/auth/.well-known/jwks.json', { name: 'GET /auth/.well-known/jwks.json' });
    expectStatus(res, 200, 'jwks');
  });
}

// Profiles and channels: a viewer's own account, and the channel pages and
// handles they visit.
function users(catalog) {
  const token = accessToken();
  const video = pickVideo(catalog.videos);
  let me = null;
  group('own account', () => {
    const res = api('GET', '/users/me', { name: 'GET /users/me', token });
    if (expectStatus(res, 200, 'own profile')) me = json(res);
    expectStatus(api('GET', '/users/me/preferences', { name: 'GET /users/me/preferences', token }), 200, 'preferences');
  });
  group('channel page', () => {
    expectStatus(api('GET', `/channels/${video.channelId}`, { name: 'GET /channels/{id}', token }), 200, 'channel');
    const about = api('GET', `/channels/${video.channelId}/about`, { name: 'GET /channels/{id}/about', token });
    expectStatus(about, 200, 'channel about');
    const handle = seedHandle(Math.floor(Math.random() * SEED_USERS));
    const resolved = api('GET', `/handles/${encodeURIComponent(handle)}`, { name: 'GET /handles/{handle}', token });
    expectStatus(resolved, 200, 'handle');
    // A public profile, as another viewer sees it: the caller's own, the one
    // id an iteration knows.
    if (!me || !me.id) return;
    expectStatus(api('GET', `/users/${me.id}`, { name: 'GET /users/{id}', token }), 200, 'user profile');
  });
}

// The catalogue: lists, a video's page data, its thumbnails and captions,
// and a channel's uploads.
function video(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  group('catalogue', () => {
    expectStatus(api('GET', '/videos', { name: 'GET /videos', token, query: { limit: 20 } }), 200, 'video list');
    expectStatus(api('GET', '/categories', { name: 'GET /categories', token }), 200, 'categories');
  });
  group('video', () => {
    expectStatus(api('GET', `/videos/${v.id}`, { name: 'GET /videos/{id}', token }), 200, 'video');
    const thumbs = api('GET', `/videos/${v.id}/thumbnails`, { name: 'GET /videos/{id}/thumbnails', token });
    expectStatus(thumbs, 200, 'thumbnails');
    const captions = api('GET', `/videos/${v.id}/captions`, { name: 'GET /videos/{id}/captions', token });
    expectStatus(captions, 200, 'captions');
    const uploads = api('GET', '/videos', {
      name: 'GET /videos?channelId',
      token,
      query: { channelId: v.channelId, limit: 20 },
    });
    expectStatus(uploads, 200, 'channel videos');
  });
}

// Playback beyond the heartbeat: the descriptor, a session opened, reported
// on and closed, and the resume position saved and read.
function playback(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  group('start playback', () => {
    expectStatus(api('GET', `/playback/${v.id}`, { name: 'GET /playback/{videoId}', token }), 200, 'playback');
  });
  const session = openSession(v.id, token, `k6-${exec.vu.idInTest}-${randomHex(6)}`);
  if (!session) return;
  group('heartbeats', () => {
    for (let i = 1; i <= 3; i++) heartbeat(session.id, token, i * 10, '720p');
  });
  group('position', () => {
    const put = api('PUT', `/playback/${v.id}/position`, {
      name: 'PUT /playback/{videoId}/position',
      token,
      body: { positionSeconds: 30 },
    });
    expectStatus(put, 200, 'resume position');
    const get = api('GET', `/playback/${v.id}/position`, { name: 'GET /playback/{videoId}/position', token });
    expectStatus(get, 200, 'read position');
  });
  const end = api('DELETE', `/playback/sessions/${session.id}`, {
    name: 'DELETE /playback/sessions/{id}',
    token,
    expected: [204],
  });
  expectStatus(end, 204, 'end session');
}

// Comments: posting one, reading a video's and another's, the comment and
// its replies, and liking it.
function comments(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  let comment = null;
  group('comment', () => {
    const created = api('POST', `/videos/${v.id}/comments`, {
      name: 'POST /videos/{id}/comments',
      token,
      body: { text: `k6 comment (${randomHex(6)})` },
      expected: [201],
    });
    if (expectStatus(created, 201, 'comment')) comment = json(created);
  });
  group('read', () => {
    const list = api('GET', `/videos/${v.id}/comments`, { name: 'GET /videos/{id}/comments', token, query: { limit: 20 } });
    expectStatus(list, 200, 'list comments');
    const other = pickVideo(catalog.videos);
    const more = api('GET', `/videos/${other.id}/comments`, { name: 'GET /videos/{id}/comments', token, query: { limit: 20 } });
    expectStatus(more, 200, 'list comments');
  });
  if (!comment || !comment.id) return;
  group('thread', () => {
    expectStatus(api('GET', `/comments/${comment.id}`, { name: 'GET /comments/{id}', token }), 200, 'comment');
    const replies = api('GET', `/comments/${comment.id}/replies`, { name: 'GET /comments/{id}/replies', token, query: { limit: 20 } });
    expectStatus(replies, 200, 'replies');
    const liked = api('PUT', `/comments/${comment.id}/rating`, {
      name: 'PUT /comments/{id}/rating',
      token,
      body: { rating: 'like' },
    });
    expectStatus(liked, 200, 'rate comment');
  });
}

// Engagement: rating a video, the counts on two video pages, a channel's
// subscription button, subscribing, and the viewer's subscriptions and
// history.
function engagement(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  group('rate', () => {
    const res = api('PUT', `/videos/${v.id}/rating`, {
      name: 'PUT /videos/{id}/rating',
      token,
      body: { rating: Math.random() < 0.85 ? 'like' : 'dislike' },
    });
    expectStatus(res, 200, 'rate video');
  });
  group('stats', () => {
    expectStatus(api('GET', `/videos/${v.id}/stats`, { name: 'GET /videos/{id}/stats', token }), 200, 'video stats');
    const other = pickVideo(catalog.videos);
    expectStatus(api('GET', `/videos/${other.id}/stats`, { name: 'GET /videos/{id}/stats', token }), 200, 'video stats');
  });
  group('subscribe', () => {
    const state = api('GET', `/channels/${v.channelId}/subscription`, {
      name: 'GET /channels/{id}/subscription',
      token,
      expected: [200, 404],
    });
    expectStatus(state, [200, 404], 'subscription state');
    const sub = api('PUT', `/channels/${v.channelId}/subscription`, { name: 'PUT /channels/{id}/subscription', token });
    expectStatus(sub, 200, 'subscribe');
  });
  group('library', () => {
    const subs = api('GET', '/users/me/subscriptions', { name: 'GET /users/me/subscriptions', token, query: { limit: 20 } });
    expectStatus(subs, 200, 'my subscriptions');
    const history = api('GET', '/users/me/history', { name: 'GET /users/me/history', token, query: { limit: 20 } });
    expectStatus(history, 200, 'history');
  });
}

// The feeds, signed in: home, trending, subscriptions and a video's related
// list. feed hydrates them from video, users, engagement and
// recommendations, so this loads those too.
function feed(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  group('feeds', () => {
    expectStatus(api('GET', '/feed/home', { name: 'GET /feed/home', token, query: { limit: 30 } }), 200, 'home feed');
    const trending = api('GET', '/feed/trending', { name: 'GET /feed/trending', token, query: { limit: 30 } });
    expectStatus(trending, 200, 'trending feed');
    const subs = api('GET', '/feed/subscriptions', { name: 'GET /feed/subscriptions', token, query: { limit: 30 } });
    expectStatus(subs, 200, 'subscription feed');
    const related = api('GET', `/videos/${v.id}/related`, { name: 'GET /videos/{id}/related', token, query: { limit: 20 } });
    expectStatus(related, 200, 'related');
  });
}

// Searching: suggestions as a term is typed, then two searches.
function search() {
  const token = Math.random() < 0.5 ? accessToken() : null;
  group('search', () => {
    for (let i = 0; i < 2; i++) {
      const term = pick(SEARCH_TERMS);
      const suggest = api('GET', '/search/suggest', { name: 'GET /search/suggest', token, query: { q: term.slice(0, 3) } });
      expectStatus(suggest, 200, 'suggest');
      const results = api('GET', '/search', { name: 'GET /search', token, query: { q: term, limit: 20 } });
      expectStatus(results, 200, 'search');
    }
  });
}

// Playlists: the viewer's own (one per VU, made on its first iteration),
// adding to it, Watch Later and liked videos.
function playlists(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  if (!mine.playlistId) {
    const created = api('POST', '/playlists', {
      name: 'POST /playlists',
      token,
      body: { title: `k6 playlist ${exec.vu.idInTest}` },
      expected: [201],
    });
    if (!expectStatus(created, 201, 'create playlist')) return;
    mine.playlistId = (json(created) || {}).id;
    if (!mine.playlistId) return;
  }
  const id = mine.playlistId;
  group('playlist', () => {
    expectStatus(api('GET', '/playlists', { name: 'GET /playlists', token, query: { limit: 20 } }), 200, 'my playlists');
    expectStatus(api('GET', `/playlists/${id}`, { name: 'GET /playlists/{id}', token }), 200, 'playlist');
    const items = api('GET', `/playlists/${id}/items`, { name: 'GET /playlists/{id}/items', token, query: { limit: 20 } });
    expectStatus(items, 200, 'playlist items');
    // 409: already in the playlist.
    const added = api('POST', `/playlists/${id}/items`, {
      name: 'POST /playlists/{id}/items',
      token,
      body: { videoId: v.id },
      expected: [201, 409],
    });
    expectStatus(added, [201, 409], 'add to playlist');
  });
  group('library', () => {
    const later = api('GET', '/users/me/watch-later', { name: 'GET /users/me/watch-later', token, query: { limit: 20 } });
    expectStatus(later, 200, 'watch later');
    const save = api('PUT', `/users/me/watch-later/${v.id}`, { name: 'PUT /users/me/watch-later/{videoId}', token });
    expectStatus(save, 200, 'save for later');
    expectStatus(api('GET', '/users/me/liked', { name: 'GET /users/me/liked', token, query: { limit: 20 } }), 200, 'liked');
  });
}

// Notifications: the inbox and its badge, preferences, a channel's bell, and
// marking everything read.
function notifications(catalog) {
  const token = accessToken();
  const v = pickVideo(catalog.videos);
  group('inbox', () => {
    expectStatus(api('GET', '/notifications', { name: 'GET /notifications', token, query: { limit: 20 } }), 200, 'inbox');
    const count = api('GET', '/notifications/unread-count', { name: 'GET /notifications/unread-count', token });
    expectStatus(count, 200, 'unread count');
    const prefs = api('GET', '/users/me/notification-preferences', { name: 'GET /users/me/notification-preferences', token });
    expectStatus(prefs, 200, 'notification preferences');
    // 404: not subscribed to the channel.
    const bell = api('GET', `/channels/${v.channelId}/notification-subscription`, {
      name: 'GET /channels/{id}/notification-subscription',
      token,
      expected: [200, 404],
    });
    expectStatus(bell, [200, 404], 'bell level');
    const read = api('POST', '/notifications/read-all', { name: 'POST /notifications/read-all', token });
    expectStatus(read, 200, 'read all');
  });
}

// Analytics: the client's beacons (impressions and clicks, batched), and a
// creator reading their own channel's and a video's figures.
function analytics(catalog) {
  const token = accessToken();
  const channelId = ownChannel(token, catalog);
  group('beacons', () => {
    for (let i = 0; i < 3; i++) {
      const now = new Date().toISOString();
      const events = Array.from({ length: 10 }, () => {
        const v = pickVideo(catalog.videos);
        return {
          kind: Math.random() < 0.9 ? 'impression' : 'thumbnail-click',
          occurredAt: now,
          videoId: v.id,
          channelId: v.channelId,
          surface: pick(['feed', 'search', 'related']),
        };
      });
      const res = api('POST', '/analytics/events', { name: 'POST /analytics/events', token, body: { events }, expected: [202] });
      expectStatus(res, 202, 'beacons');
    }
  });
  if (!channelId || !mine.videos.length) return;
  const to = new Date().toISOString().slice(0, 10);
  const from = new Date(Date.now() - 27 * 86400000).toISOString().slice(0, 10);
  group('studio', () => {
    const channel = api('GET', `/analytics/channels/${channelId}/overview`, {
      name: 'GET /analytics/channels/{id}/overview',
      token,
      query: { from, to },
    });
    expectStatus(channel, 200, 'channel overview');
    const realtime = api('GET', `/analytics/channels/${channelId}/realtime`, {
      name: 'GET /analytics/channels/{id}/realtime',
      token,
    });
    expectStatus(realtime, 200, 'channel realtime');
    const v = pick(mine.videos);
    const overview = api('GET', `/analytics/videos/${v.id}/overview`, {
      name: 'GET /analytics/videos/{id}/overview',
      token,
      query: { from, to, granularity: 'hour' },
    });
    expectStatus(overview, 200, 'video overview');
  });
}

const SERVICES = { auth, users, video, playback, comments, engagement, feed, search, playlists, notifications, analytics };

export function service(catalog, hot) {
  if (!catalog.videos.length) return;
  SERVICES[hot](catalog);
}
