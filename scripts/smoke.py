"""End-to-end smoke test of the creator and viewer paths against a running monolith."""
import base64
import json
import sys
import time
import urllib.error
import urllib.request
import uuid
from urllib.parse import urljoin

BASE = sys.argv[1]
SAMPLE = sys.argv[2]


# An 8x8 JPEG, so the script needs nothing beyond the standard library.
TINY_JPEG = base64.b64decode(
    "/9j/4AAQSkZJRgABAgAAAQABAAD//gAQTGF2YzYyLjI4LjEwMgD/2wBDAAg+Pkk+SVVVVVVVVWRdZGhoaGRkZGRoaGhwcHCDg4Nw"
    "cHBoaHBwfHyDg4+Tj4eHg4eTk5ubm7q6srLZ2eD/////xABMAAEBAAAAAAAAAAAAAAAAAAAABgEBAQAAAAAAAAAAAAAAAAAABgcQ"
    "AQAAAAAAAAAAAAAAAAAAAAARAQAAAAAAAAAAAAAAAAAAAAD/wAARCAAIAAgDASIAAhEAAxEA/9oADAMBAAIRAxEAPwCLAE1/f//Z"
)
WEBVTT = b"WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nHello from the smoke test\n"


def call(method, path, body=None, token=None, raw=None, url=None, expect=None, headers=None):
    data = raw if raw is not None else (json.dumps(body).encode() if body is not None else None)
    req = urllib.request.Request(url or BASE + path, data=data, method=method)
    if body is not None:
        req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    if token:
        req.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(req) as res:
            code, headers, text = res.status, res.headers, res.read()
    except urllib.error.HTTPError as err:
        code, headers, text = err.code, err.headers, err.read()
    label = f"{method} {path or url[:60]}"
    if expect and code not in expect:
        print(f"FAIL {label} -> {code}: {text[:400]!r}")
        sys.exit(1)
    print(f"ok   {label} -> {code}")
    return code, headers, text


def js(text):
    return json.loads(text) if text else None


def upload_via(path, request, data, token):
    """Ask for a pre-signed URL, PUT the bytes straight to the store with the
    headers it names, and return the key to confirm."""
    _, _, t = call("POST", path, request, token=token, expect=[201])
    issued = js(t)
    assert issued["method"] == "PUT", issued
    call("PUT", None, raw=data, url=issued["url"], headers=issued["headers"], expect=[200])
    return issued["key"]


name = "e2e" + uuid.uuid4().hex[:8]
call("POST", "/users", {"username": name, "password": "a long enough password", "displayName": name}, expect=[201])
_, _, t = call("POST", "/auth/token", {"username": name, "password": "a long enough password"}, expect=[200])
tok = js(t)["access"]
call("POST", "/channels", {"handle": "@" + name, "title": name}, token=tok, expect=[201])

payload = open(SAMPLE, "rb").read()
_, _, t = call("POST", "/videos", {"title": "E2E clip", "filename": "sample.mp4", "sizeBytes": len(payload),
                                   "contentType": "video/mp4"}, token=tok, expect=[201])
created = js(t)
vid, upload = created["video"]["id"], created["upload"]

parts = []
size = upload.get("partSizeBytes") or len(payload)
for p in upload["parts"]:
    n = p["partNumber"]
    chunk = payload[(n - 1) * size:n * size]
    if not chunk:
        continue
    _, h, _ = call("PUT", None, raw=chunk, url=p["url"], expect=[200])
    parts.append({"partNumber": n, "etag": h["ETag"].strip('"')})

call("POST", f"/uploads/{upload['id']}/complete", {"parts": parts}, token=tok, expect=[200, 202])
call("POST", f"/videos/{vid}/publish", token=tok, expect=[200, 202])

status = None
for _ in range(90):
    _, _, t = call("GET", f"/videos/{vid}", token=tok, expect=[200])
    status = js(t)["status"]
    if status in ("published", "failed"):
        break
    time.sleep(2)
print("video status:", status)
if status != "published":
    call("GET", f"/videos/{vid}/transcode", token=tok)
    sys.exit(1)

# The creator adds a caption track and a custom thumbnail, each uploaded
# straight to the store through a pre-signed URL and then confirmed.
key = upload_via(f"/videos/{vid}/captions/uploads",
                 {"language": "en", "contentType": "text/vtt", "sizeBytes": len(WEBVTT)}, WEBVTT, tok)
call("POST", f"/videos/{vid}/captions", {"language": "en", "label": "English", "objectKey": key},
     token=tok, expect=[201])
_, _, t = call("GET", f"/videos/{vid}/captions", expect=[200])
tracks = js(t).get("items", [])
if [c["language"] for c in tracks] != ["en"]:
    print("FAIL the uploaded caption track is not listed:", tracks)
    sys.exit(1)
_, _, vtt = call("GET", None, url=tracks[0]["url"], expect=[200])
if vtt != WEBVTT:
    print("FAIL the caption track does not hold what was uploaded")
    sys.exit(1)

key = upload_via(f"/videos/{vid}/thumbnails/uploads",
                 {"contentType": "image/jpeg", "sizeBytes": len(TINY_JPEG)}, TINY_JPEG, tok)
_, _, t = call("PUT", f"/videos/{vid}/thumbnail", {"objectKey": key}, token=tok, expect=[200])
if js(t)["kind"] != "uploaded" or not js(t)["selected"]:
    print("FAIL the uploaded thumbnail is not selected:", js(t))
    sys.exit(1)
_, _, t = call("GET", f"/videos/{vid}/thumbnails", expect=[200])
selected = [th for th in js(t).get("items", []) if th["selected"]]
if len(selected) != 1 or not selected[0]["url"].split("?")[0].endswith(key):
    print("FAIL the custom thumbnail is not the selected one:", selected)
    sys.exit(1)
_, h, img = call("GET", None, url=selected[0]["url"], expect=[200])
if img != TINY_JPEG or h["Content-Type"] != "image/jpeg":
    print("FAIL the thumbnail is not served as uploaded")
    sys.exit(1)
print("caption and custom thumbnail uploaded")

# The creator brands the channel the same way.
channel = created["video"]["channelId"]
branding = {}
for kind in ("avatar", "banner"):
    branding[kind + "Key"] = upload_via(
        f"/channels/{channel}/branding/uploads",
        {"kind": kind, "contentType": "image/jpeg", "sizeBytes": len(TINY_JPEG)}, TINY_JPEG, tok)
_, _, t = call("PUT", f"/channels/{channel}/branding", branding, token=tok, expect=[200])
avatar = js(t).get("avatarUrl", "")
if branding["avatarKey"] not in avatar:
    print("FAIL the channel avatar was not set:", js(t))
    sys.exit(1)
_, _, img = call("GET", None, url=avatar, expect=[200])
if img != TINY_JPEG:
    print("FAIL the avatar is not served as uploaded")
    sys.exit(1)
print("channel avatar and banner set")

_, _, t = call("GET", f"/playback/{vid}", expect=[200])
info = js(t)
print("renditions:", [r.get("profile") or r.get("height") for r in info.get("renditions", [])])
_, _, master = call("GET", f"/playback/{vid}/manifest.m3u8", expect=[200])
variant = next(l for l in master.decode().splitlines() if l and not l.startswith("#"))
_, _, vtext = call("GET", None, url=urljoin(f"{BASE}/playback/{vid}/manifest.m3u8", variant), expect=[200])
segment = next(l for l in vtext.decode().splitlines() if l and not l.startswith("#"))
variant_url = urljoin(f"{BASE}/playback/{vid}/manifest.m3u8", variant)
_, _, seg = call("GET", None, url=urljoin(variant_url, segment), expect=[200])
print("first segment bytes:", len(seg))

_, _, t = call("POST", "/playback/sessions", {"videoId": vid, "clientId": "e2e-client", "device": "web"}, expect=[201])
session = js(t)["id"]
for pos in (0, 1, 2, 3, 4, 4.5):
    call("POST", f"/playback/sessions/{session}/heartbeat", {"positionSeconds": pos}, expect=[202])
    time.sleep(1)
call("DELETE", f"/playback/sessions/{session}", expect=[204, 200, 202])

# A second user engages with the video, as a viewer would.
fan = "fan" + uuid.uuid4().hex[:8]
call("POST", "/users", {"username": fan, "password": "a long enough password", "displayName": fan}, expect=[201])
_, _, t = call("POST", "/auth/token", {"username": fan, "password": "a long enough password"}, expect=[200])
fan_tok = js(t)["access"]
call("POST", "/channels", {"handle": "@" + fan, "title": fan}, token=fan_tok, expect=[201])
call("PUT", f"/videos/{vid}/rating", {"rating": "like"}, token=fan_tok, expect=[200, 204])
call("POST", f"/videos/{vid}/comments", {"text": "Lovely clip"}, token=fan_tok, expect=[201])
_, _, t = call("GET", f"/videos/{vid}/comments", expect=[200])
print("comments:", [c.get("text") for c in js(t).get("items", [])])
call("PUT", f"/channels/{channel}/subscription", token=fan_tok, expect=[200, 201, 204])
time.sleep(3)
_, _, t = call("GET", f"/videos/{vid}/stats", expect=[200])
stats = js(t)
print("stats:", stats)
if stats["views"] != 1 or stats["likes"] != 1:
    print("FAIL the view or the like did not reach engagement")
    sys.exit(1)

# Feeds: the subscriber sees the creator's upload, hydrated from four
# modules; the anonymous home feed ranks it from recommendations' projection.
found = False
for _ in range(10):
    _, _, t = call("GET", "/feed/subscriptions", token=fan_tok, expect=[200])
    items = js(t).get("items", [])
    found = any(i["videoId"] == vid for i in items)
    if found:
        break
    time.sleep(1)
if not found:
    print("FAIL the subscription feed does not show the upload")
    sys.exit(1)
card = next(i for i in items if i["videoId"] == vid)
print("subscription card:", {k: card.get(k) for k in ("title", "channelTitle", "durationSeconds")})
_, _, t = call("GET", "/feed/home", expect=[200])
print("anonymous home feed items:", len(js(t).get("items", [])))
call("GET", f"/videos/{vid}/related", expect=[200])

# The creator hears about the comment and the new subscriber, and sees the
# view in analytics.
count = 0
for _ in range(10):
    _, _, t = call("GET", "/notifications/unread-count", token=tok, expect=[200])
    count = js(t).get("count", js(t).get("unread", 0))
    if count >= 2:
        break
    time.sleep(1)
_, _, t = call("GET", "/notifications", token=tok, expect=[200])
kinds = [n.get("kind") for n in js(t).get("items", [])]
print("creator notifications:", kinds)
if len(kinds) < 2:
    print("FAIL the creator was not notified of the comment and the subscriber")
    sys.exit(1)
_, _, t = call("GET", f"/analytics/channels/{channel}/realtime", token=tok, expect=[200])
print("realtime analytics:", js(t))
call("GET", f"/analytics/channels/{channel}/realtime", token=fan_tok, expect=[403])

# Playlists and search.
call("PUT", f"/users/me/watch-later/{vid}", token=fan_tok, expect=[200, 201, 204])
_, _, t = call("GET", "/users/me/watch-later", token=fan_tok, expect=[200])
if vid not in t.decode():
    print("FAIL watch later does not hold the video")
    sys.exit(1)
found = False
for _ in range(10):
    _, _, t = call("GET", "/search?q=E2E", expect=[200])
    found = vid in t.decode()
    if found:
        break
    time.sleep(1)
if not found:
    print("FAIL search does not find the published video")
    sys.exit(1)
print("search finds the video")

call("PUT", f"/videos/{vid}/visibility", {"visibility": "private"}, token=tok, expect=[200])
call("GET", f"/playback/{vid}/manifest.m3u8", expect=[403, 404])
# Hiding the video is a privacy event every index must act on.
gone = False
for _ in range(10):
    _, _, t = call("GET", "/search?q=E2E", expect=[200])
    gone = vid not in t.decode()
    if gone:
        break
    time.sleep(1)
if not gone:
    print("FAIL search still returns the video after it was made private")
    sys.exit(1)
print("search no longer returns the private video")
print("E2E PASSED")
