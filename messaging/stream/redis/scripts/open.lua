-- Bind the delivery mode to the group across processes and restarts.
local group, start, mode = ARGV[1], ARGV[2], ARGV[3]
local named = string.sub(group, 1, 2) == 'g:'
local existing = named and redis.call('HGET', KEYS[2], group)
local result = redis.pcall('XGROUP', 'CREATE', KEYS[1], group, start, 'MKSTREAM')
if result.err then
    if not string.find(result.err, '^BUSYGROUP') then return result end
    if named and existing ~= mode then return 0 end
elseif named then
    redis.call('HSET', KEYS[2], group, mode)
end
return 1
