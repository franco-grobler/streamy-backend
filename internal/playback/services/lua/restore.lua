-- Return claims whose write failed, so a later flush writes them.
-- KEYS: dirty.
-- ARGV: now, key prefix, then id, session, view, resume (1/0) per claim.
for i = 3, #ARGV, 4 do
  local id = ARGV[i]
  local key = ARGV[2] .. 's:' .. id
  local f = redis.call('HMGET', key, 'vid', 'rm')
  if f[1] and f[2] ~= '1' then
    local upd = {}
    if ARGV[i + 1] == '1' then push(upd, 'sd', '1') end
    if ARGV[i + 2] == '1' then push(upd, 'vp', '1') end
    if ARGV[i + 3] == '1' then push(upd, 'rd', '1', 'ra', '0') end
    if #upd > 0 then redis.call('HSET', key, unpack(upd)) end
    redis.call('ZADD', KEYS[1], 'LT', ARGV[1], id)
  end
end

return 1
