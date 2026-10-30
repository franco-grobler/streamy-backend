-- Forget the sessions in an index, whose rows are being deleted. Each is
-- left as a tombstone until it expires, so a late heartbeat neither credits
-- it nor seeds it back from rows not yet deleted.
-- KEYS: index, dirty, active.
-- ARGV: key prefix.
-- Returns how many of them were still open.
local open = 0
for _, id in ipairs(redis.call('ZRANGE', KEYS[1], 0, -1)) do
  local key = ARGV[1] .. 's:' .. id
  local f = redis.call('HMGET', key, 'vid', 'rm', 'en')
  if f[1] and f[2] ~= '1' then
    if not set(f[3]) then open = open + 1 end
    redis.call('HSET', key, 'rm', '1')
    redis.call('ZREM', KEYS[2], id)
    redis.call('ZREM', KEYS[3], id)
  end
end
redis.call('DEL', KEYS[1])

return open
