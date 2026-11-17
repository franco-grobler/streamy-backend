// A seeded random source, for what must come out the same in every run:
// seed.js's data, which both builds must start from (README, "Same data in
// every run"). The scenarios keep Math.random: their traffic is the same
// in distribution, not in each choice.

// mulberry32: small, fast, and good enough to spread choices evenly.
export function seeded(seed) {
  let a = seed >>> 0;
  const next = () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  return {
    next,
    // An integer in [0, n).
    int: (n) => Math.floor(next() * n),
    pick: (items) => items[Math.floor(next() * items.length)],
    // k distinct items, in the order drawn.
    sample(items, k) {
      const pool = items.slice();
      const out = [];
      while (out.length < k && pool.length) out.push(pool.splice(Math.floor(next() * pool.length), 1)[0]);
      return out;
    },
  };
}

// A 32-bit seed from a string (FNV-1a), so that each account and phase
// draws from a sequence of its own.
export function seedOf(text) {
  let h = 0x811c9dc5;
  for (let i = 0; i < text.length; i++) {
    h ^= text.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return h >>> 0;
}
