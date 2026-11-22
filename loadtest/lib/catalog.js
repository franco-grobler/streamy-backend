// What there is to browse and watch. Discovered once, in setup(), and handed
// to every VU, so that load is spread across real ids rather than invented
// ones that would only exercise the 404 path.
import { POPULARITY, ZIPF_EXPONENT } from './config.js';
import { api, json } from './http.js';
import { seeded, seedOf } from './random.js';
import { pick } from './util.js';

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

// The catalogue in popularity order, and each rank's cumulative weight;
// built once per VU.
let ranked = null;

// A video to watch, rate or comment on. POPULARITY=uniform: any, alike.
// zipf: the video at popularity rank k with weight 1 / k^ZIPF_EXPONENT, as
// views on YouTube fall off with rank (Cha et al., IMC 2007). The ranks are
// a seeded shuffle of the catalogue, so the same videos are popular in both
// builds, and popularity does not follow the title order (and so the
// account).
export function pickVideo(videos) {
  if (POPULARITY === 'uniform') return pick(videos);
  if (!ranked || ranked.videos.length !== videos.length) {
    const order = seeded(seedOf('popularity')).sample(videos, videos.length);
    let total = 0;
    const cumulative = order.map((_, k) => (total += 1 / Math.pow(k + 1, ZIPF_EXPONENT)));
    ranked = { videos: order, cumulative, total };
  }
  const x = Math.random() * ranked.total;
  let lo = 0;
  let hi = ranked.cumulative.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (ranked.cumulative[mid] < x) lo = mid + 1;
    else hi = mid;
  }
  return ranked.videos[lo];
}
