// Sign-up and sign-in: POST /users, then POST /auth/token, then a refresh.
// Every iteration is a new account, so this is the write-heavy, CPU-heavy
// (Argon2id) path, and is weighted lightly in the mixed profiles.
import { group } from 'k6';
import exec from 'k6/execution';
import { api, expectStatus } from '../lib/http.js';
import { login, refresh, register } from '../lib/auth.js';
import { PASSWORD, USERNAME } from '../lib/config.js';
import { randomHex, think } from '../lib/util.js';

export function auth() {
  let username = USERNAME;
  let password = PASSWORD;

  // With a fixed account there is nothing to register; the scenario then
  // exercises login and refresh only.
  if (!USERNAME) {
    username = `k6-${exec.vu.idInTest}-${exec.vu.iterationInScenario}-${randomHex(6)}`;
    password = `k6-password-${randomHex(12)}`;
    group('register', () => {
      register(username, password, `k6 viewer ${exec.vu.idInTest}`);
    });
    think(0.5);
  }

  let pair = null;
  group('login', () => {
    pair = login(username, password);
  });
  if (!pair) return;
  think(0.5);

  group('refresh', () => {
    const renewed = refresh(pair.refresh);
    if (renewed) pair = renewed;
  });

  group('key set', () => {
    // What every module verifies tokens against.
    const res = api('GET', '/auth/.well-known/jwks.json', { name: 'GET /auth/.well-known/jwks.json' });
    expectStatus(res, 200, 'jwks');
  });

  if (!USERNAME) {
    group('own profile', () => {
      const res = api('GET', '/users/me', { name: 'GET /users/me', token: pair.access });
      expectStatus(res, 200, 'own profile');
    });
  }
}
