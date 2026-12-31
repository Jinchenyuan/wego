// Command comparison measures one configuration per process.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"math/bits"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

type config struct {
	Backend, Scenario     string
	Workers, Size, Repeat int
}

func (c config) groups() int {
	if c.Scenario == "fanout" {
		return 2
	}
	if c.Scenario == "publish" {
		return 0
	}
	return 1
}
func (c config) attempts() int {
	if c.Scenario == "retry" {
		return 2
	}
	return 1
}

const burst = 2048
const capacity = 4096

type event struct {
	id, group  int
	start, end time.Time
}
type slot struct {
	state [2]atomic.Uint64
	done  chan event
}
type run struct {
	config
	ctx        context.Context
	cancel     context.CancelFunc
	data       []byte
	slots      []slot
	gate       chan struct{}
	publish    func(string, []byte) error
	cleanup    []func() error
	wg         sync.WaitGroup
	client     *redis.Client
	key        string
	commands   atomic.Int64
	members    [2]atomic.Int64
	checkGroup func()
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
func require(ok bool, why string) {
	if !ok {
		panic(why)
	}
}
func number(id string) int {
	n, err := strconv.Atoi(id)
	check(err)
	require(n > 0, "invalid id")
	return n
}
func (r *run) worker(f func())    { r.wg.Go(f) }
func (r *run) add(f func() error) { r.cleanup = append(r.cleanup, f) }
func (r *run) close() {
	r.cancel()
	for i := len(r.cleanup) - 1; i >= 0; i-- {
		check(r.cleanup[i]())
	}
	r.wg.Wait()
	for i := range r.slots {
		require(len(r.slots[i].done) == 0, "extra completion")
	}
}
func (r *run) setup(c config) {
	r.config = c
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.data = make([]byte, c.Size)
	for i := range r.data {
		r.data[i] = byte(i*37 + 19)
	}
	lanes := c.Workers
	if c.Scenario == "burst" {
		lanes = burst
		r.gate = make(chan struct{})
	}
	r.slots = make([]slot, lanes)
	for i := range r.slots {
		r.slots[i].done = make(chan event, c.groups())
	}
	switch c.Backend {
	case "wego-memory":
		r.wego(false)
	case "watermill-memory":
		r.watermill(false)
	case "channel":
		r.channel()
	case "wego-redis", "watermill-redis", "redis":
		r.connect()
		switch c.Backend {
		case "wego-redis":
			r.wego(true)
		case "watermill-redis":
			r.watermill(true)
		case "redis":
			r.nativeRedis()
		}
	default:
		panic("unknown backend")
	}
}

// Keep the original payload immutable, including in the mixed-size run.
func (r *run) payload(id int) []byte {
	if r.Scenario == "pressure" {
		sizes := [...]int{1024, 4096, 32768, 65536, 131072, 262144}
		return r.data[:sizes[id%len(sizes)]]
	}
	if r.Scenario == "mixed" {
		return r.data[:[...]int{128, 4096, 65536}[id%3]]
	}
	return r.data
}

func (r *run) lane(id int) *slot { return &r.slots[(id-1)%len(r.slots)] }
func (r *run) send(id int) time.Time {
	s := r.lane(id)
	for g := range r.groups() {
		s.state[g].Store(uint64(id) << 2)
	}
	str := strconv.Itoa(id)
	t := time.Now()
	check(r.publish(str, r.payload(id)))
	return t
}

// One outstanding ID per lane. Low bits count deliveries independently per group.
func (r *run) handle(id, g, member int, data []byte) bool {
	if r.gate != nil {
		<-r.gate
	}
	require(bytes.Equal(data, r.payload(id)), "payload mismatch")
	if r.Scenario == "compete" {
		r.members[member].Add(1)
	}
	v := r.lane(id).state[g].Add(1)
	require(int(v>>2) == id && int(v&3) <= r.attempts(), "duplicate or unexpected delivery")
	return int(v&3) == r.attempts()
}
func (r *run) finish(e event) {
	s := r.lane(e.id)
	require(s.state[e.group].CompareAndSwap(uint64(e.id)<<2|uint64(r.attempts()), 0), "unexpected or duplicate ack")
	select {
	case s.done <- e:
	default:
		panic("completion queue overflow")
	}
}

// Fixed logarithmic buckets, as in the Wego runtime benchmarks.
type histogram [64 * 60]uint64

func (h *histogram) add(d time.Duration) {
	require(d >= 0, "negative latency")
	n := uint64(d)
	shift := max(0, bits.Len64(n)-7)
	h[shift*64+int(n>>shift)]++
}
func (h *histogram) quantiles() [4]uint64 {
	var count uint64
	for _, v := range h {
		count += v
	}
	var q [4]uint64
	if count == 0 {
		return q
	}
	for j, p := range []uint64{500, 950, 990, 999} {
		target := (count*p + 999) / 1000
		for i, v := range h {
			if v >= target {
				shift := max(0, i/64-1)
				q[j] = uint64(i-shift*64) << shift
				break
			}
			target -= v
		}
	}
	return q
}

type sample struct {
	count                int
	pub, delivery, final histogram
}

func (r *run) collect(id int, start time.Time, s *sample) {
	var last time.Time
	var mask int
	for range r.groups() {
		e := <-r.lane(id).done
		require(e.id == id && mask&(1<<e.group) == 0, "unexpected completion")
		mask |= 1 << e.group
		if e.end.After(last) {
			last = e.end
		}
		s.delivery.add(e.start.Sub(start))
	}
	if r.groups() > 0 {
		s.final.add(last.Sub(start))
	}
	s.count++
}

type result struct {
	config
	Window, Count, Deliveries, Acks                 int
	Seconds, DrainSeconds                           float64
	Publish, Delivery, Final                        [4]uint64
	CPU, RedisCPU                                   float64
	Bytes, Allocs, RedisCommands, Heap, GC, PauseNS uint64
	Goroutines                                      int
	PeakRSSKiB, RedisBytes, Pending, Lag            int64
	Members                                         [2]int64
}

func usage() (float64, int64) {
	var u syscall.Rusage
	check(syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	return float64(u.Utime.Nano()+u.Stime.Nano()) / 1e9, u.Maxrss
}
func (r *run) window(d time.Duration, index int, seq []int) result {
	out := result{config: r.config, Window: index}
	samples := make([]sample, r.Workers)
	var before, after runtime.MemStats
	started := make([]time.Time, burst)
	for i := range r.members {
		r.members[i].Store(0)
	}
	base, _ := r.server()
	runtime.ReadMemStats(&before)
	cpu, _ := usage()
	cmds := r.commands.Load()
	start := time.Now()
	until := start.Add(d)
	stopTrim := r.trimHistory()
	var wg sync.WaitGroup
	if r.gate != nil {
		for i := range r.Workers {
			wg.Go(func() {
				for j := i; j < burst; j += r.Workers {
					started[j] = r.send(j + 1)
					samples[i].pub.add(time.Since(started[j]))
				}
			})
		}
		wg.Wait()
		drain := time.Now()
		close(r.gate)
		for j, t := range started {
			r.collect(j+1, t, &samples[0])
		}
		out.DrainSeconds = time.Since(drain).Seconds()
	} else {
		for i := range r.Workers {
			wg.Go(func() {
				s := &samples[i]
				for time.Now().Before(until) {
					id := seq[i]*r.Workers + i + 1
					seq[i]++
					t := r.send(id)
					s.pub.add(time.Since(t))
					r.collect(id, t, s)
				}
			})
		}
		wg.Wait()
	}
	trimmed := stopTrim()
	out.Seconds = time.Since(start).Seconds()
	out.RedisCommands = uint64(r.commands.Load() - cmds)
	out.CPU, out.PeakRSSKiB = usage()
	out.CPU -= cpu
	runtime.ReadMemStats(&after)
	out.RedisCPU, out.RedisBytes = r.server()
	out.RedisCPU -= base
	out.Heap = after.HeapAlloc
	out.GC = uint64(after.NumGC - before.NumGC)
	out.Goroutines = runtime.NumGoroutine()
	out.PauseNS = after.PauseTotalNs - before.PauseTotalNs
	out.Bytes = after.TotalAlloc - before.TotalAlloc
	out.Allocs = after.Mallocs - before.Mallocs
	var total sample
	for i := range samples {
		s := &samples[i]
		total.count += s.count
		for j := range s.pub {
			total.pub[j] += s.pub[j]
			total.delivery[j] += s.delivery[j]
			total.final[j] += s.final[j]
		}
	}
	require(total.count > 0, "empty window")
	out.Count = total.count
	out.Acks = total.count * r.groups()
	out.Deliveries = out.Acks * r.attempts()
	out.Publish = total.pub.quantiles()
	out.Delivery = total.delivery.quantiles()
	out.Final = total.final.quantiles()
	if r.checkGroup != nil {
		r.checkGroup()
	}
	if r.client != nil {
		r.verifyStream(out.Count, trimmed)
	}
	if r.Scenario == "compete" {
		for i := range r.members {
			out.Members[i] = r.members[i].Load()
		}
		require(out.Members[0]+out.Members[1] == int64(total.count), "incorrect competition total")
		if index > 0 {
			require(out.Members[0] > 0 && out.Members[1] > 0, "one member received nothing")
		}
	}
	return out
}

func main() {
	var c config
	flag.StringVar(&c.Backend, "backend", "", "adapter")
	flag.StringVar(&c.Scenario, "case", "ack", "ack, mixed, pressure, headers, compare, clone, private, publish, retry, compete, fanout, burst, soak")
	flag.IntVar(&c.Workers, "workers", 8, "in-flight limit")
	flag.IntVar(&c.Size, "size", 128, "payload bytes")
	flag.IntVar(&c.Repeat, "repeat", 1, "repetition index")
	warm := flag.Duration("warm", time.Second, "warmup")
	duration := flag.Duration("duration", 3*time.Second, "measurement per window")
	windows := flag.Int("windows", 1, "number of samples")
	flag.Parse()
	require(c.Workers > 0 && c.Size > 0 && *duration > 0 && *windows > 0, "bad config")
	switch c.Scenario {
	case "ack", "fanout", "soak":
	case "pressure":
		require(c.Size == 262144 && c.Backend == "wego-memory", "alternating buffer sizes")
	case "headers":
		require(c.Backend == "wego-memory" || c.Backend == "wego-redis", "headers and middleware workload")
	case "mixed":
		require(c.Size == 65536 && c.Backend == "wego-memory", "mixed-size memory workload")
	case "compare", "clone":
		require(c.Backend == "watermill-memory", "Watermill payload controls")
	case "private":
		require(c.Backend == "wego-redis", "private group requires Wego Redis")
	case "publish":
		require(c.Backend != "channel", "a channel without a receiver is not a publisher")
	case "burst":
		require(*windows == 1, "one burst per process")
	case "compete":
		require(c.Workers%2 == 0 && c.Backend != "watermill-memory" && c.Backend != "channel", "unsupported competition")
	case "retry":
		require(c.Backend != "redis" && c.Backend != "channel", "native baseline has no retry")
	default:
		panic("unknown case")
	}
	watchdog := time.AfterFunc(30*time.Second, func() { panic("setup timeout") })
	var r run
	r.setup(c)
	// Separate an address-only match from full content verification and
	// from giving each publisher an independently reusable send buffer.
	publish := r.publish
	switch c.Scenario {
	case "compare":
		src := bytes.Clone(r.data)
		r.publish = func(id string, _ []byte) error { return publish(id, src) }
	case "clone":
		r.publish = func(id string, data []byte) error { return publish(id, bytes.Clone(data)) }
	}
	defer func() { watchdog.Stop() }()
	seq := make([]int, c.Workers)
	if *warm > 0 && r.gate == nil {
		watchdog.Reset(*warm + 20*time.Second)
		r.window(*warm, 0, seq)
	}
	enc := json.NewEncoder(os.Stdout)
	for i := 1; i <= *windows; i++ {
		watchdog.Reset(*duration + 20*time.Second)
		out := r.window(*duration, i, seq)
		check(enc.Encode(out))
	}
	watchdog.Reset(15 * time.Second)
	r.close()
}
