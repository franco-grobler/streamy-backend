import { sleep } from 'k6';
import { THINK_TIME } from './config.js';

export function pick(items) {
  return items[Math.floor(Math.random() * items.length)];
}

export function randomHex(length) {
  let out = '';
  for (let i = 0; i < length; i++) out += Math.floor(Math.random() * 16).toString(16);
  return out;
}

// A random RFC 4122 v4 identifier, for anonymous client ids.
export function uuid() {
  const h = randomHex(32);
  const variant = ((parseInt(h[16], 16) & 0x3) | 0x8).toString(16);
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-4${h.slice(13, 16)}-${variant}${h.slice(17, 20)}-${h.slice(20, 32)}`;
}

// A human-ish pause of THINK_TIME seconds on average, jittered by +-50%.
export function think(scale = 1) {
  if (THINK_TIME <= 0) return;
  sleep(THINK_TIME * scale * (0.5 + Math.random()));
}

export const SEARCH_TERMS = [
  'music', 'cooking', 'travel', 'review', 'tutorial', 'live', 'news', 'gaming',
  'football', 'cats', 'science', 'history', 'how to', 'vlog', 'unboxing', 'go',
];
