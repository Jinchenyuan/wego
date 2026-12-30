local stream, group, owner = KEYS[1], ARGV[1], ARGV[2]
if string.sub(group, 1, 4) == 'tmp:' then
    local removed = redis.call('XGROUP', 'DESTROY', stream, group)
    redis.call('DEL', KEYS[2], KEYS[3])
    return removed
end
-- DELCONSUMER also destroys that consumer's PEL. Leave pending entries
-- intact for other instances to claim after their idle timeout.
local pending = redis.pcall('XPENDING', stream, group, '-', '+', 1, owner)
if pending.err then
    if string.find(pending.err, '^NOGROUP') then return 0 end
    return pending
end
if #pending == 0 then
    return redis.call('XGROUP', 'DELCONSUMER', stream, group, owner)
end
return 0
