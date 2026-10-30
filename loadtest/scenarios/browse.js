// Browsing: feeds, the catalogue, search, a video page and a channel page.
// Read-heavy and hydration-heavy, which is where the micro-services build
// pays for fan-out (docs/design/telemetry.md, "Browse").
import { group } from 'k6';
import { api, expectStatus, json } from '../lib/http.js';
import { maybeToken } from '../lib/auth.js';
import { pick, SEARCH_TERMS, think } from '../lib/util.js';

export function browse(catalog) {
  const token = maybeToken(0.5);
  let videos = catalog.videos;

  group('feeds', () => {
    const home = api('GET', '/feed/home', { name: 'GET /feed/home', token, query: { limit: 30 } });
    expectStatus(home, 200, 'home feed');
    const items = ((json(home) || {}).items || []).map((i) => ({ id: i.videoId, channelId: i.channelId }));
    if (items.length) videos = items;

    const trending = api('GET', '/feed/trending', { name: 'GET /feed/trending', token, query: { limit: 30 } });
    expectStatus(trending, 200, 'trending feed');

    if (token) {
      const subs = api('GET', '/feed/subscriptions', { name: 'GET /feed/subscriptions', token, query: { limit: 30 } });
      expectStatus(subs, 200, 'subscription feed');
    }
  });
  think();

  group('catalogue', () => {
    const list = api('GET', '/videos', { name: 'GET /videos', token, query: { limit: 20 } });
    expectStatus(list, 200, 'video list');
    const categories = api('GET', '/categories', { name: 'GET /categories', token });
    expectStatus(categories, 200, 'categories');
  });
  think();

  group('search', () => {
    const term = pick(SEARCH_TERMS);
    const suggest = api('GET', '/search/suggest', { name: 'GET /search/suggest', token, query: { q: term.slice(0, 3) } });
    expectStatus(suggest, 200, 'suggest');
    const results = api('GET', '/search', { name: 'GET /search', token, query: { q: term, limit: 20 } });
    expectStatus(results, 200, 'search');
  });
  think();

  if (!videos.length) return;
  const video = pick(videos);

  group('video page', () => {
    const page = api('GET', `/videos/${video.id}`, { name: 'GET /videos/{id}', token });
    expectStatus(page, 200, 'video');
    const stats = api('GET', `/videos/${video.id}/stats`, { name: 'GET /videos/{id}/stats', token });
    expectStatus(stats, 200, 'video stats');
    const comments = api('GET', `/videos/${video.id}/comments`, { name: 'GET /videos/{id}/comments', token, query: { limit: 20 } });
    expectStatus(comments, 200, 'comments');
    const related = api('GET', `/videos/${video.id}/related`, { name: 'GET /videos/{id}/related', token, query: { limit: 20 } });
    expectStatus(related, 200, 'related');
  });
  think();

  if (!video.channelId) return;
  group('channel page', () => {
    const channel = api('GET', `/channels/${video.channelId}`, { name: 'GET /channels/{id}', token });
    expectStatus(channel, 200, 'channel');
    const about = api('GET', `/channels/${video.channelId}/about`, { name: 'GET /channels/{id}/about', token });
    expectStatus(about, 200, 'channel about');
    const uploads = api('GET', '/videos', { name: 'GET /videos?channelId', token, query: { channelId: video.channelId, limit: 20 } });
    expectStatus(uploads, 200, 'channel videos');
  });
}
