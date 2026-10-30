-- Apply one heartbeat: playback.md's crediting rule, the same as
-- applyBeat in live.go, operation for operation.
-- KEYS: session, dirty, active.
-- ARGV: id, now, position, rate, quality, buffering (1/0), paused (1/0),
--       credit cap (s), ttl (ms), key prefix.
-- Returns {'missing'}, {'removed'}, {'ended'}, or
--         {'ok', video id, viewer id, view crossed (1/0), switched (1/0)}.
local key, dirty, active = KEYS[1], KEYS[2], KEYS[3]
local id, now_s = ARGV[1], ARGV[2]

local f = redis.call('HMGET', key,
  'vid', 'rm', 'en', 'last', 'pos', 'w', 'buf', 'th', 'vr', 'pl', 'q', 'uid')
if not f[1] then return {'missing'} end
if f[2] == '1' then return {'removed'} end
if set(f[3]) then return {'ended'} end

local now, last = tonumber(now_s), num(f[4])
local pos, rate = tonumber(ARGV[3]), tonumber(ARGV[4])
if rate <= 0 then rate = 1 end
local buffering, paused, cap = ARGV[6] == '1', ARGV[7] == '1', tonumber(ARGV[8])

-- Replicas' clocks differ slightly: time never runs backwards for a session.
local elapsed = math.max(0, (now - last) / 1e6)
local watched, buffered = num(f[6]), num(f[7])
local playing = not paused and not buffering
if playing and f[10] == '1' then
  local moved = pos - num(f[5])
  if moved > 0 then
    watched = watched + math.min(math.min(elapsed, moved / rate), cap)
  end
end
if buffering then buffered = buffered + math.min(elapsed, cap) end

local quality, prev = ARGV[5], f[11] or ''
local switched = 0
if prev ~= '' and quality ~= '' and quality ~= prev then switched = 1 end
if quality == '' then quality = prev end

local last_s = now_s
if now < last then last_s = f[4] end

local fields = {
  'pl', playing and '1' or '0', 'q', quality, 'last', last_s, 'lh', now_s,
  'pos', ARGV[3], 'w', fmt(watched), 'buf', fmt(buffered), 'sd', '1',
}
local uid = f[12] or ''
if uid ~= '' then push(fields, 'rd', '1', 'pt', now_s) end
-- The view threshold is crossed here, inside one atomic script, so exactly
-- one heartbeat of the session, on whichever replica, sees it crossed.
local crossed = 0
if f[9] ~= '1' and watched >= num(f[8]) then
  crossed = 1
  push(fields, 'vr', '1', 'vp', '1', 'va', now_s)
end
redis.call('HSET', key, unpack(fields))
redis.call('PEXPIRE', key, ARGV[9])

redis.call('ZADD', dirty, 'LT', now_s, id)
redis.call('ZADD', active, last_s, id)
local vidx = ARGV[10] .. 'v:' .. f[1]
redis.call('ZADD', vidx, now_s, id)
redis.call('PEXPIRE', vidx, ARGV[9])
if uid ~= '' then
  local uidx = ARGV[10] .. 'u:' .. uid
  redis.call('ZADD', uidx, now_s, id)
  redis.call('PEXPIRE', uidx, ARGV[9])
end

return {'ok', f[1], uid, crossed, switched}
