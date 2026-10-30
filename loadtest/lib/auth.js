// Accounts and tokens. Each VU logs in once and keeps its token pair in
// VU-local state, refreshing the access token shortly before it expires, as a
// real client would. Logins are expensive by design (Argon2id), so a load run
// that logged in on every iteration would mostly measure the password hasher.
import encoding from 'k6/encoding';
import exec from 'k6/execution';
import { fail } from 'k6';
import { api, expectStatus, json } from './http.js';
import { PASSWORD, SEED_PASSWORD, SEED_PREFIX, SEED_USERS, USERNAME } from './config.js';

// Refresh this long before the access token expires.
const REFRESH_MARGIN_SECONDS = 30;

export function seedUsername(n) {
  return `${SEED_PREFIX}-user-${n}`;
}

export function seedHandle(n) {
  return `@${SEED_PREFIX}-ch-${n}`;
}

// The channel handle an account claims: stable, so a rerun finds the channel
// it already has rather than trying to claim a second one. Handles match
// ^@[A-Za-z0-9._-]{3,30}$.
export function handleFor(credentials) {
  if (credentials.seedIndex !== undefined) return seedHandle(credentials.seedIndex);
  const name = credentials.username.replace(/[^A-Za-z0-9._-]/g, '-').slice(0, 30);
  return `@${name.padEnd(3, '_')}`;
}

// The account this VU acts as: USERNAME if given, else a seeded account.
export function credentialsForVU() {
  if (USERNAME) return { username: USERNAME, password: PASSWORD };
  const n = (exec.vu.idInTest - 1) % SEED_USERS;
  return { username: seedUsername(n), password: SEED_PASSWORD, seedIndex: n };
}

// POST /users. 201 on creation, 409 when the username is taken; both leave
// the account usable.
export function register(username, password, displayName) {
  const res = api('POST', '/users', {
    name: 'POST /users',
    body: { username, password, displayName: displayName || username, country: 'ZA' },
    expected: [201, 409],
  });
  expectStatus(res, [201, 409], 'register');
  return res;
}

// POST /auth/token. Returns the token pair, or null.
export function login(username, password) {
  const res = api('POST', '/auth/token', {
    name: 'POST /auth/token',
    body: { username, password },
  });
  if (!expectStatus(res, 200, 'login')) return null;
  return json(res);
}

// POST /auth/token/refresh. Returns the new token pair, or null.
export function refresh(refreshToken) {
  const res = api('POST', '/auth/token/refresh', {
    name: 'POST /auth/token/refresh',
    body: { refresh: refreshToken },
  });
  if (!expectStatus(res, 200, 'refresh')) return null;
  return json(res);
}

// The expiry of a JWT, in seconds since the epoch, read without verifying it.
export function expiry(token) {
  try {
    const payload = JSON.parse(encoding.b64decode(token.split('.')[1], 'rawurl', 's'));
    return payload.exp || 0;
  } catch (_) {
    return 0;
  }
}

// VU-local token state.
const state = { pair: null, credentials: null };

// A valid access token for this VU, logging in or refreshing as needed.
// Fails the iteration when the account cannot log in at all.
export function accessToken() {
  if (!state.credentials) state.credentials = credentialsForVU();
  const now = Date.now() / 1000;

  if (state.pair && expiry(state.pair.access) - REFRESH_MARGIN_SECONDS > now) {
    return state.pair.access;
  }
  if (state.pair && expiry(state.pair.refresh) > now) {
    const renewed = refresh(state.pair.refresh);
    if (renewed) {
      state.pair = renewed;
      return renewed.access;
    }
  }

  const { username, password } = state.credentials;
  state.pair = login(username, password);
  if (!state.pair) {
    fail(`cannot log in as ${username}; run seed.js first, or set USERNAME and PASSWORD`);
  }
  return state.pair.access;
}

// About half of real traffic is signed in; the rest is anonymous.
export function maybeToken(probability = 0.5) {
  return Math.random() < probability ? accessToken() : null;
}
