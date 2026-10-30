-- Open or seed a session, unless one is already held under the key.
-- KEYS: session, dirty, active, then the video and viewer indexes (open
--       sessions only).
-- ARGV: id, last, now, ttl (ms), index cutoff, dirty (1/0), open (1/0),
--       then the hash's field/value pairs.
-- Returns 1 when written, 0 when the key existed.
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end

local fields = {}
for i = 8, #ARGV do fields[#fields + 1] = ARGV[i] end
redis.call('HSET', KEYS[1], unpack(fields))
redis.call('PEXPIRE', KEYS[1], ARGV[4])

if ARGV[6] == '1' then redis.call('ZADD', KEYS[2], 'LT', ARGV[3], ARGV[1]) end
if ARGV[7] == '1' then
  redis.call('ZADD', KEYS[3], ARGV[2], ARGV[1])
  for i = 4, #KEYS do
    -- Members untouched for a TTL belong to sessions that have expired.
    redis.call('ZREMRANGEBYSCORE', KEYS[i], '-inf', '(' .. ARGV[5])
    redis.call('ZADD', KEYS[i], ARGV[3], ARGV[1])
    redis.call('PEXPIRE', KEYS[i], ARGV[4])
  end
end

return 1
