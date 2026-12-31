-- All entries belong to one physical group and one reader. Validate
-- ownership and attempt before changing anything, including the leases.
local stream, leases = KEYS[1], KEYS[2]
local group, owner = ARGV[1], ARGV[2]
local valid, result, seen = {}, {}, {}
for i = 3, #ARGV, 2 do
    local id = ARGV[i]
    local p = redis.pcall('XPENDING', stream, group, id, id, 1)
    if p.err and not string.find(p.err, '^NOGROUP') then return p end
    if not seen[id] and p[1] and p[1][2] == owner and p[1][4] == tonumber(ARGV[i+1]) then
        valid[#valid+1], result[#result+1], seen[id] = id, 1, true
    else
        result[#result+1] = 0
    end
end
if #valid > 0 then
    local kind = redis.call('TYPE', leases).ok
    if kind ~= 'none' and kind ~= 'hash' then return redis.error_reply('WRONGTYPE expected hash') end
    if not redis.acl_check_cmd('XACK', stream, group, unpack(valid)) or
       not redis.acl_check_cmd('HDEL', leases, unpack(valid)) then
        return redis.error_reply('NOPERM for acknowledgement')
    end
    local count = redis.call('XACK', stream, group, unpack(valid))
    redis.call('HDEL', leases, unpack(valid))
    if count ~= #valid then return redis.error_reply('unexpected XACK count') end
end
return result
