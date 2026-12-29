-- Protect both the unread suffix and the pending list of every group.
-- Determine the boundary and trim atomically with respect to group creation.
local stream, cutoff = KEYS[1], ARGV[1]
if redis.call('EXISTS', stream) == 0 then return 0 end
local groups = redis.call('XINFO', 'GROUPS', stream)
if #groups == 0 then return 0 end

-- ID components are uint64. Compare decimal strings without rounding in Lua.
local function less(a, b)
    if #a ~= #b then return #a < #b end
    return a < b
end
local function protect(id)
    local ms, seq = string.match(id, '^(%d+)%-(%d+)$')
    local t, n = string.match(cutoff, '^(%d+)%-(%d+)$')
    if less(ms, t) or (ms == t and less(seq, n)) then cutoff = id end
end
for _,g in ipairs(groups) do
    local name, last
    for i=1,#g,2 do
        if g[i] == 'name' then name = g[i+1] end
        if g[i] == 'last-delivered-id' then last = g[i+1] end
    end
    local pending = redis.call('XPENDING', stream, name, '-', '+', 1)
    if #pending > 0 then protect(pending[1][1]) end
    local unread = redis.call('XRANGE', stream, '(' .. last, '+', 'COUNT', 1)
    if #unread > 0 then protect(unread[1][1]) end
end
return redis.call('XTRIM', stream, 'MINID', '=', cutoff)
