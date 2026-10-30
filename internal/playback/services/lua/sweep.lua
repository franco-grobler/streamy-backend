-- End up to limit sessions silent since before cutoff.
-- KEYS: active, dirty.
-- ARGV: now, cutoff, limit, key prefix, ttl (ms).
-- Returns {members taken from active, {{id, state}, ...}}.
local ids = redis.call('ZRANGE', KEYS[1], '-inf', '(' .. ARGV[2], 'BYSCORE',
  'LIMIT', 0, tonumber(ARGV[3]))
local out = {}
for _, id in ipairs(ids) do
  redis.call('ZREM', KEYS[1], id)
  local key = ARGV[4] .. 's:' .. id
  local f = redis.call('HMGET', key, 'vid', 'rm', 'en', 'last')
  if f[1] and f[2] ~= '1' and not set(f[3]) and num(f[4]) < tonumber(ARGV[2]) then
    end_one(key, ARGV[1])
    redis.call('PEXPIRE', key, ARGV[5])
    redis.call('ZADD', KEYS[2], 'LT', ARGV[1], id)
    out[#out + 1] = {id, redis.call('HGETALL', key)}
  end
end

return {#ids, out}
