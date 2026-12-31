package main

import (
	"context"
	"crypto/rand"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func (r *run) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r *run) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { r.commands.Add(1); return next(ctx, cmd) }
}
func (r *run) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		r.commands.Add(int64(len(cmds)))
		return next(ctx, cmds)
	}
}
func (r *run) connect() {
	addr := os.Getenv("WEGO_REDIS_ADDR")
	require(addr != "", "set WEGO_REDIS_ADDR to a dedicated server")
	r.client = redis.NewClient(&redis.Options{Addr: addr, PoolSize: 320, MaxActiveConns: 320, MaxRetries: -1})
	r.client.AddHook(r)
	check(r.client.Ping(r.ctx).Err())
	namespace := "comparison:" + rand.Text()
	r.key = namespace
	r.add(func() error {
		ctx := context.Background()
		r.wg.Wait()
		keys, err := r.client.Keys(ctx, namespace+"*").Result()
		check(err)
		if len(keys) > 0 {
			check(r.client.Del(ctx, keys...).Err())
		}
		return r.client.Close()
	})
}
func (r *run) server() (float64, int64) {
	if r.client == nil {
		return 0, 0
	}
	info, err := r.client.Info(r.ctx, "cpu", "memory").Result()
	check(err)
	var cpu float64
	var used int64
	for line := range strings.SplitSeq(info, "\r\n") {
		k, v, _ := strings.Cut(line, ":")
		switch k {
		case "used_cpu_sys", "used_cpu_user":
			f, err := strconv.ParseFloat(v, 64)
			check(err)
			cpu += f
		case "used_memory":
			used, err = strconv.ParseInt(v, 10, 64)
			check(err)
		}
	}
	require(used > 0, "missing INFO data")
	return cpu, used
}
func (r *run) verifyStream(n int, trimmed int64) {
	size, err := r.client.XLen(r.ctx, r.key).Result()
	check(err)
	require(size+trimmed == int64(n), "Redis length mismatch")
	info, err := r.client.XInfoGroups(r.ctx, r.key).Result()
	check(err)
	require(len(info) == r.groups(), "missing groups")
	for _, g := range info {
		require(g.Pending == 0 && g.Lag == 0, "Redis backlog")
	}
	// Each new window starts with the same empty history. Keep the groups.
	check(r.client.XTrimMaxLen(r.ctx, r.key, 0).Err())
}

// With one group, only entries strictly before the oldest pending ID (or
// last delivered ID when none are pending) are safe to remove. Do not trim
// unread entries even if the publisher outruns all workers.
const safeTrim = `
local groups = redis.call('XINFO', 'GROUPS', KEYS[1])
if #groups ~= 1 then return redis.error_reply('expected one group') end
local g = {}
for i=1,#groups[1],2 do g[groups[1][i]] = groups[1][i+1] end
local p = redis.call('XPENDING', KEYS[1], g.name)
return redis.call('XTRIM', KEYS[1], 'MINID', p[2] or g['last-delivered-id'])
`

func (r *run) trimHistory() func() int64 {
	if r.client == nil || r.Size < 65536 || r.groups() != 1 {
		return func() int64 { return 0 }
	}
	stop := make(chan struct{})
	done := make(chan int64)
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		var total int64
		for {
			select {
			case <-tick.C:
				n, err := r.client.Eval(r.ctx, safeTrim, []string{r.key}).Int64()
				check(err)
				total += n
			case <-stop:
				done <- total
				return
			}
		}
	}()
	return func() int64 { close(stop); return <-done }
}
