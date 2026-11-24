// A thin layer over k6/http: JSON in and out, a bearer token when given, and
// a route-template `name` tag so that metrics group by endpoint rather than by
// every distinct URL.
import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { BASE_URL } from './config.js';

// Responses from endpoints the build does not serve yet (404/405/501 on a
// route that the spec defines). Counted separately so a run against a
// partially implemented build shows what is missing rather than only failing.
export const unimplemented = new Counter('streamy_unimplemented_endpoints');

// Requests that got a status they did not expect, as http_req_failed counts
// them, but as a count: calibration's stop rule (profiles.js, STOP_AT)
// needs a level's failures to add up to a share of a whole hold, which a
// rate over a level's first few requests cannot say.
export const failedRequests = new Counter('streamy_failed_requests');

// The live session store's share of each playback request, from its
// Server-Timing (`live;dur=<ms>`), and the rest of the request without it.
// With the Valkey store that share is a network round trip paid the same in
// both builds, so a comparison reports it apart rather than inside the
// latency the architecture is responsible for.
export const liveStore = new Trend('streamy_live_store_duration', true);
export const excludingLive = new Trend('streamy_req_duration_excluding_live', true);

// liveMillis reads the live store's time from a Server-Timing header, or
// returns null when the request did not use the store.
function liveMillis(res) {
  const header = res.headers['Server-Timing'];
  if (!header) return null;
  const m = /(?:^|,)\s*live;dur=([0-9.]+)/.exec(header);
  return m ? parseFloat(m[1]) : null;
}

// Statuses that are expected outcomes (validation, conflicts) and should not
// count towards http_req_failed. Each call states its own.
function params(name, token, expected, extra = {}) {
  const headers = { Accept: 'application/json', ...(extra.headers || {}) };
  if (token) headers.Authorization = `Bearer ${token}`;
  return {
    ...extra,
    headers,
    tags: { name, ...(extra.tags || {}) },
    responseCallback: http.expectedStatuses(...expected),
  };
}

// Calls the API. `name` is the route template, e.g. "GET /videos/{id}".
export function api(method, path, { body, token, name, expected = [200], tags, query } = {}) {
  let url = BASE_URL + path;
  if (query) {
    const qs = Object.entries(query)
      .filter(([, v]) => v !== undefined && v !== null && v !== '')
      .map(([k, v]) => `${encodeURIComponent(k)}=${encodeURIComponent(v)}`)
      .join('&');
    if (qs) url += `?${qs}`;
  }
  const extra = { tags };
  let payload = null;
  if (body !== undefined) {
    payload = JSON.stringify(body);
    extra.headers = { 'Content-Type': 'application/json' };
  }
  const label = name || `${method} ${path}`;
  const res = http.request(method, url, payload, params(label, token, expected, extra));
  const live = liveMillis(res);
  if (live !== null) {
    const t = { name: label, ...(tags || {}) };
    liveStore.add(live, t);
    excludingLive.add(Math.max(0, res.timings.duration - live), t);
  }
  if (!expected.includes(res.status)) failedRequests.add(1, { name: label });
  if ((res.status === 404 || res.status === 405 || res.status === 501) && !expected.includes(res.status)) {
    // 404 is ambiguous: a missing route, or a missing resource. A bare
    // text/plain 404 is the mux's own, i.e. the route is not mounted.
    const type = res.headers['Content-Type'] || '';
    if (res.status !== 404 || !type.includes('json')) unimplemented.add(1, { name: label });
  }
  return res;
}

// Checks the status, tagging the check with the endpoint, and returns
// whether it matched.
// LOG_FAILURES=1 logs every failed check with its status and the start of
// the body, which is what explains a failure rate; off by default so a load
// run's output stays a summary.
const LOG_FAILURES = Boolean(__ENV.LOG_FAILURES);

export function expectStatus(res, expected, name) {
  const wanted = Array.isArray(expected) ? expected : [expected];
  const ok = check(res, { [`${name} is ${wanted.join('|')}`]: (r) => wanted.includes(r.status) });
  if (!ok && LOG_FAILURES) {
    const body = typeof res.body === 'string' ? res.body.slice(0, 300) : '';
    console.warn(`${name}: got ${res.status} for ${res.request.method} ${res.url.split('?')[0]}: ${body}`);
  }
  return ok;
}

// Parses a JSON body, or returns null without throwing.
export function json(res) {
  try {
    return res.json();
  } catch (_) {
    return null;
  }
}
