-- End a session and claim it, so the caller writes its final state.
-- KEYS: session, dirty, active.
-- ARGV: id, now, resume interval (us), ttl (ms).
-- Returns {'missing'}, {'removed'}, {'ended'} or {'ok', claim}.
local f = redis.call('HMGET', KEYS[1], 'vid', 'rm', 'en')
if not f[1] then return {'missing'} end
if f[2] == '1' then return {'removed'} end
if set(f[3]) then return {'ended'} end

end_one(KEYS[1], ARGV[2])
redis.call('PEXPIRE', KEYS[1], ARGV[4])
redis.call('ZREM', KEYS[3], ARGV[1])
redis.call('ZREM', KEYS[2], ARGV[1])

return {'ok', claim_one(KEYS[1], ARGV[1], ARGV[2], tonumber(ARGV[3]), KEYS[2])}
