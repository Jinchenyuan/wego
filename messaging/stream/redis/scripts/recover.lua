-- All eligibility checks, ownership changes and attempt reads share one
-- server-side snapshot. Never let an idle scan bypass a scheduled retry.
local stream, delays, leases = unpack(KEYS)
local group, owner = ARGV[1], ARGV[2]
local limit, idle, cursor = tonumber(ARGV[3]), tonumber(ARGV[4]), ARGV[5]
-- Most reads have no delayed retries. Only fetch the server clock for
-- an actual schedule or an idle scan, and reuse the first score for wait.
local earliest = redis.call('ZRANGE', delays, 0, 0, 'WITHSCORES')
local now
if earliest[2] or cursor ~= '' then
    local t = redis.call('TIME')
    now = t[1]*1000 + math.floor(t[2]/1000)
end
local ids, due = {}, {}
local nextCursor = ''

local waiting = redis.call('XPENDING', stream, group, '-', '+', limit, 'retry')
for _,p in ipairs(waiting) do ids[#ids+1] = p[1] end
if #ids < limit and earliest[2] and tonumber(earliest[2]) <= now then
    local ready = redis.call('ZRANGEBYSCORE', delays, '-inf', now, 'LIMIT', 0, limit-#ids)
    for _,id in ipairs(ready) do
        local p = redis.call('XPENDING', stream, group, id, id, 1)
        if #p > 0 and p[1][2] == 'delayed' then
            ids[#ids+1], due[#due+1] = id, id
        else
            redis.call('ZREM', delays, id)
        end
    end
end
if #ids < limit and cursor ~= '' then
    local start = cursor == '0-0' and '-' or '(' .. cursor
    local count = math.min(128, limit*10)
    local page = redis.call('XPENDING', stream, group, start, '+', count)
    nextCursor = '0-0'
    for i,p in ipairs(page) do
        if p[2] ~= 'retry' and p[2] ~= 'delayed' and p[3] >= idle
            and tonumber(redis.call('HGET', leases, p[1]) or 0) <= now then
            ids[#ids+1] = p[1]
        end
        if #ids == limit or i == count then
            nextCursor = p[1]
            break
        end
    end
end
local messages = {}
if #ids > 0 then
    -- Fail before claiming if we cannot remove the old scheduling state.
    if not redis.acl_check_cmd('HDEL', leases, ids[1]) or
        (#due > 0 and not redis.acl_check_cmd('ZREM', delays, due[1])) then
        return redis.error_reply('NOPERM for recovery cleanup')
    end
    redis.call('HLEN', leases)
    messages = redis.call('XCLAIM', stream, group, owner, 0, unpack(ids))
    redis.call('HDEL', leases, unpack(ids))
    if #due > 0 then redis.call('ZREM', delays, unpack(due)) end
end
-- The due pass may have removed stale entries as well as claimed ones.
if earliest[2] and tonumber(earliest[2]) <= now then
    earliest = redis.call('ZRANGE', delays, 0, 0, 'WITHSCORES')
end
local wait = earliest[2] and math.max(0,tonumber(earliest[2])-now) or -1
-- If no recovery work won priority, try the unread suffix in this round
-- trip. When empty, the client still blocks outside Lua. New entries always
-- start at attempt one and need no additional XPENDING lookup.
local fresh = #messages == 0
if fresh and ARGV[6] ~= '1' then
    local rows = redis.call('XREADGROUP', 'GROUP', group, owner, 'COUNT', limit, 'STREAMS', stream, '>')
    if rows then messages = rows[1][2] end
end
local result = {nextCursor, wait}
for _,m in ipairs(messages) do
    local attempt = 1
    if not fresh then
        local p = redis.call('XPENDING', stream, group, m[1], m[1], 1)
        attempt = p[1][4]
    end
    -- Compact the adapter's normal layout. Preserve arbitrary field order
    -- and validation of malformed entries via the generic decoder.
    local v = m[2]
    if #v == 12 and v[1] == 'id' and v[3] == 'key' and v[5] == 'type'
        and v[7] == 'data' and v[9] == 'headers' and v[11] == 'published' then
        result[#result+1] = {m[1], attempt, v[2], v[4], v[6], v[8], v[10], v[12]}
    else
        result[#result+1] = {m[1], attempt, v}
    end
end
return result
