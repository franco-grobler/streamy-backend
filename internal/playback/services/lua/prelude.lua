-- Shared by every live-session script; services/live_valkey.go prepends it.
--
-- A session is a hash under <prefix>s:<id>. Times are Unix microseconds as
-- integer strings, 0 for none; lh (last heartbeat) and en (ended) are empty
-- when unset. Seconds are written with %.17g, which round-trips a double, so
-- Go reads back exactly what the script computed.

local function num(v)
  if not v or v == '' then return 0 end
  return tonumber(v)
end

local function set(v)
  return v and v ~= ''
end

local function fmt(x)
  return string.format('%.17g', x)
end

local function push(t, ...)
  for _, v in ipairs({...}) do t[#t + 1] = v end
end

-- end_one marks the session at key ended at now and owed a write; a
-- signed-in viewer's resume position is owed too.
local function end_one(key, now)
  local f = redis.call('HMGET', key, 'uid', 'pt')
  local fields = {'en', now, 'sd', '1'}
  if set(f[1]) then
    push(fields, 'rd', '1')
    if num(f[2]) == 0 then push(fields, 'pt', now) end
  end
  redis.call('HSET', key, unpack(fields))
end

-- claim_one takes what a flush owes the session at key as of now, clearing
-- it, and returns {id, session, view, resume, state}, the state as it was
-- before clearing; nil when nothing is owed. A resume position not yet due
-- puts the session back in dirty for when it is.
local function claim_one(key, id, now, interval, dirty)
  local h = redis.call('HGETALL', key)
  if #h == 0 then return nil end
  local m = {}
  for i = 1, #h, 2 do m[h[i]] = h[i + 1] end
  if m.rm == '1' then return nil end

  local s, v, r = 0, 0, 0
  local upd = {}
  if m.sd == '1' then s = 1; push(upd, 'sd', '0') end
  if m.vp == '1' then v = 1; push(upd, 'vp', '0') end
  if set(m.uid) and m.rd == '1' then
    local ra = num(m.ra)
    if set(m.en) or tonumber(now) - ra >= interval then
      r = 1
      push(upd, 'rd', '0', 'ra', now)
    else
      redis.call('ZADD', dirty, string.format('%d', ra + interval), id)
    end
  end
  if #upd > 0 then redis.call('HSET', key, unpack(upd)) end
  if s + v + r == 0 then return nil end

  return {id, s, v, r, h}
end
