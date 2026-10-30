// What there is to browse and watch. Discovered once, in setup(), and handed
// to every VU, so that load is spread across real ids rather than invented
// ones that would only exercise the 404 path.
import { api, json } from './http.js';

export function discover(limit = 50) {
  const videos = new Map();

  const list = api('GET', '/videos', { name: 'GET /videos', query: { limit }, expected: [200] });
  for (const item of (json(list) || {}).items || []) {
    if (item.id) videos.set(item.id, { id: item.id, channelId: item.channelId });
  }

  if (videos.size === 0) {
    const trending = api('GET', '/feed/trending', { name: 'GET /feed/trending', query: { limit }, expected: [200] });
    for (const item of (json(trending) || {}).items || []) {
      if (item.videoId) videos.set(item.videoId, { id: item.videoId, channelId: item.channelId });
    }
  }

  const items = Array.from(videos.values());
  const channels = Array.from(new Set(items.map((v) => v.channelId).filter(Boolean)));
  if (items.length === 0) {
    console.warn('catalog: no videos found; browse, watch and engage will skip id-based requests (run seed.js)');
  }
  return { videos: items, channels };
}
