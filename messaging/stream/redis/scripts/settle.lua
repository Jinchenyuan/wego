local stream, delays, leases, dlq = unpack(KEYS)
local group, owner, id, attempt, op = unpack(ARGV)
local duration = tonumber(ARGV[6])
-- A consumer can reclaim its own idle entry. Check both owner and attempt.
local p = redis.pcall('XPENDING', stream, group, id, id, 1)
if p.err then
    if string.find(p.err, '^NOGROUP') then return 0 end
    return p
end
if #p == 0 or p[1][2] ~= owner or p[1][4] ~= tonumber(attempt) then return 0 end

-- A script excludes concurrent writers but does not undo prior commands on
-- error. Validate cleanup operations before moving an entry or writing a DLQ.
local function requireType(key, expected)
    local kind = redis.call('TYPE', key).ok
    if kind ~= 'none' and kind ~= expected then error('WRONGTYPE expected ' .. expected) end
end
local function allowed(...)
    if not redis.acl_check_cmd(...) then error('NOPERM for receipt transition') end
end
local function nowMillis()
    local t = redis.call('TIME')
    return t[1]*1000 + math.ceil(t[2]/1000)
end
requireType(leases, 'hash')
if op == 'extend' then
    local previous = tonumber(redis.call('HGET', leases, id) or 0)
    redis.call('HSET', leases, id, math.max(previous, nowMillis()+duration))
    return 1
end

allowed('HDEL', leases, id)
if op == 'retry' then
    local target = 'retry'
    if duration > 0 then
        target = 'delayed'
        requireType(delays, 'zset')
        allowed('XCLAIM', stream, group, target, 0, id, 'JUSTID')
        allowed('ZREM', delays, id)
        redis.call('ZADD', delays, nowMillis()+duration, id)
    end
    -- Parking is not a delivery. Only claiming for processing increments Attempt.
    local moved = redis.pcall('XCLAIM', stream, group, target, 0, id, 'JUSTID')
    if moved.err or #moved == 0 then
        if duration > 0 then redis.call('ZREM', delays, id) end
        if moved.err then return moved end
        return 0
    end
else
    allowed('XACK', stream, group, id)
    if op == 'dead_letter' then
        requireType(dlq, 'stream')
        -- Always copy the original record, never the handler's mutable view.
        local original = redis.call('XRANGE', stream, id, id)
        if #original == 0 then return redis.error_reply('missing original stream entry') end
        redis.call('XADD', dlq, '*', 'source', id, 'attempt', attempt,
            'reason', ARGV[7], 'consumer', ARGV[8], 'topic', ARGV[9], 'group', ARGV[10],
            'failed', nowMillis(), unpack(original[1][2]))
    elseif op ~= 'ack' then
        return redis.error_reply('unknown receipt transition')
    end
    redis.call('XACK', stream, group, id)
end
redis.call('HDEL', leases, id)
return 1
