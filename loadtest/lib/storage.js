// Requests to presigned object-store URLs.
import http from 'k6/http';
import { STORAGE_ENDPOINT_OVERRIDE } from './config.js';

// Splits a URL into origin ("http://host:port") and the rest.
function splitURL(url) {
  const match = /^(https?:\/\/[^/]+)(\/.*)?$/.exec(url);
  if (!match) throw new Error(`not an absolute URL: ${url}`);
  return { origin: match[1], rest: match[2] || '/' };
}

// The URL to send a presigned request to, and the Host header it was signed
// for. With STORAGE_ENDPOINT_OVERRIDE the request goes there instead, and the
// original host is sent explicitly so the signature still matches.
export function presignedTarget(url) {
  const { origin, rest } = splitURL(url);
  const host = origin.replace(/^https?:\/\//, '');
  if (!STORAGE_ENDPOINT_OVERRIDE) return { url, headers: {} };
  return { url: STORAGE_ENDPOINT_OVERRIDE + rest, headers: { Host: host } };
}

export function putPresigned(url, body, contentType, name) {
  const target = presignedTarget(url);
  return http.put(target.url, body, {
    headers: { ...target.headers, 'Content-Type': contentType || 'application/octet-stream' },
    tags: { name },
    responseCallback: http.expectedStatuses(200),
  });
}

export function getPresigned(url, name) {
  const target = presignedTarget(url);
  return http.get(target.url, {
    headers: target.headers,
    tags: { name },
    responseCallback: http.expectedStatuses(200, 206),
  });
}
