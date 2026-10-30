-- End the open sessions of a video.
-- KEYS: video index, dirty, active.
-- ARGV: now, key prefix, ttl (ms).
-- Returns {{id, state}, ...}.
local out = {}
for _, id in ipairs(redis.call('ZRANGE', KEYS[1], 0, -1)) do
  local key = ARGV[2] .. 's:' .. id
  local f = redis.call('HMGET', key, 'vid', 'rm', 'en')
  if f[1] and f[2] ~= '1' and not set(f[3]) then
    end_one(key, ARGV[1])
    redis.call('PEXPIRE', key, ARGV[3])
    redis.call('ZREM', KEYS[3], id)
    redis.call('ZADD', KEYS[2], 'LT', ARGV[1], id)
    out[#out + 1] = {id, redis.call('HGETALL', key)}
  end
end

return out
