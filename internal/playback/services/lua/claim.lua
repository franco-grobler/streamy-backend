-- Claim up to limit sessions due a write. Each is removed from dirty as it
-- is claimed, so no two flushes, on any replicas, claim the same change.
-- KEYS: dirty.
-- ARGV: now, limit, resume interval (us), key prefix.
-- Returns {members taken from dirty, {claim, ...}}.
local ids = redis.call('ZRANGE', KEYS[1], '-inf', ARGV[1], 'BYSCORE',
  'LIMIT', 0, tonumber(ARGV[2]))
local out = {}
for _, id in ipairs(ids) do
  redis.call('ZREM', KEYS[1], id)
  local c = claim_one(ARGV[4] .. 's:' .. id, id, ARGV[1], tonumber(ARGV[3]), KEYS[1])
  if c then out[#out + 1] = c end
end

return {#ids, out}
