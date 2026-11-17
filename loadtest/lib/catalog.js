// What there is to browse and watch. Discovered once, in setup(), and handed
// to every VU, so that load is spread across real ids rather than invented
// ones that would only exercise the 404 path.
import { api, json } from './http.js';

// The most the listing gives per page.
const PAGE = 50;

// Every public video, sorted by title. The whole catalogue, so that load
// spreads over all of seed.js's videos rather than the newest page; by
// title, which seed.js makes the same for both builds, where ids and the
// listing's order are not.
export function discover(maxPages = 100) {
  const videos = new Map();

  let cursor = null;
  for (let page = 0; page < maxPages; page++) {
    const list = api('GET', '/videos', { name: 'GET /videos', query: { limit: PAGE, cursor }, expected: [200] });
    const body = json(list) || {};
    for (const item of body.items || []) {
      if (item.id) videos.set(item.id, { id: item.id, channelId: item.channelId, title: item.title || '' });
    }
    cursor = body.nextCursor;
    if (!cursor) break;
  }

  if (videos.size === 0) {
    const trending = api('GET', '/feed/trending', { name: 'GET /feed/trending', query: { limit: PAGE }, expected: [200] });
    for (const item of (json(trending) || {}).items || []) {
      if (item.videoId) videos.set(item.videoId, { id: item.videoId, channelId: item.channelId, title: item.title || '' });
    }
  }

  const items = Array.from(videos.values()).sort((a, b) => (a.title < b.title ? -1 : a.title > b.title ? 1 : 0));
  const channels = Array.from(new Set(items.map((v) => v.channelId).filter(Boolean))).sort();
  if (items.length === 0) {
    console.warn('catalog: no videos found; browse, watch and engage will skip id-based requests (run seed.js)');
  }
  return { videos: items, channels };
}
