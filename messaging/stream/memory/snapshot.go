package memory

import (
	"math/bits"
	"sync/atomic"
	"time"
)

// Only private copies made by the stream enter the cache. The stream lock protects free
// lists. The idle budget is independent of the number of active deliveries.
const (
	minSnapshot     = 1 << 10
	maxSnapshot     = 1 << 18
	snapshotClasses = 9
	idleCheck       = time.Minute
	maxIdleBytes    = 8 << 20
)

type snapshots struct {
	free   [snapshotClasses][]*original
	idle   int
	timer  *time.Timer
	active bool
}

func sizeClass(n int) int { return bits.Len(uint((n - 1) / minSnapshot)) }

// A miss is allocated by the caller outside the stream lock.
func (p *snapshots) reserve(size int) *original {
	class := sizeClass(size)
	free := p.free[class]
	n := len(free)
	if n == 0 {
		return nil
	}
	buf := free[n-1]
	free[n-1] = nil
	p.free[class] = free[:n-1]
	p.idle -= cap(buf.data)
	p.active = true
	buf.data = buf.data[:size]
	return buf
}

// Every buffer is allocated at its class capacity. A hot class may use
// the entire budget until a less represented size needs space.
func (p *snapshots) release(src *original) {
	size := cap(src.data)
	class := sizeClass(size)
	if need := p.idle + size - maxIdleBytes; need > 0 && !p.makeRoom(class, need) {
		return
	}
	p.free[class] = append(p.free[class], src)
	p.idle += size
	p.active = true
}

// Scan a fixed number of classes, never the queue. Drop at most 256
// pointers in one slice, even when replacing 1 KiB buffers with 256 KiB.
func (p *snapshots) makeRoom(class, need int) bool {
	victim := class
	largest := len(p.free[class]) * (minSnapshot << class)
	for i, free := range p.free {
		if used := len(free) * (minSnapshot << i); used > largest {
			victim, largest = i, used
		}
	}
	if victim == class || largest < need {
		return false
	}
	size := minSnapshot << victim
	count := (need + size - 1) / size
	free := p.free[victim]
	keep := len(free) - count
	clear(free[keep:])
	p.free[victim] = free[:keep]
	p.idle -= count * size
	return true
}

// Start one timer on the first return. Successful cache operations only
// set a flag, avoiding timer resets and clock reads on the hot path.
func (s *Stream) cache(src *original) {
	p := &s.snapshots
	p.release(src)
	if p.timer == nil {
		p.active = false
		p.timer = time.AfterFunc(idleCheck, s.trimSnapshots)
	}
}

func (s *Stream) trimSnapshots() {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &s.snapshots
	if p.timer == nil {
		return // Close won the race with the callback.
	}
	if p.idle == 0 || !p.active {
		*p = snapshots{}
		return
	}
	p.active = false
	p.timer.Reset(idleCheck)
}

// Only pooled originals need explicit lifetime tracking. Each queue entry
// owns one reference across ready, pending and retry. A reader takes an
// extra pin because Close can reclaim and settle its entry during a copy.
// Queue transitions and cache access use the stream lock. Readers can
// drop their pin without taking that lock unless they are the last owner.
type original struct {
	data []byte
	refs atomic.Int64
}

func (s *Stream) release(src *original) {
	if src == nil {
		return
	}
	if src.refs.Add(-1) == 0 && s.topics != nil {
		s.cache(src)
	}
}

// Normally the pending entry still owns the original. Only a concurrent
// close and discard or redelivery can leave the reader holding the last pin.
func (r *receipt) unpin() {
	src := r.pin
	if src == nil {
		return
	}
	r.pin = nil
	if src.refs.Add(-1) != 0 {
		return
	}
	s := r.owner.stream
	s.mu.Lock()
	if s.topics != nil {
		s.cache(src)
	}
	s.mu.Unlock()
}

// No pool miss or payload copy runs under the queue lock.
func copyOriginal(src *original, data []byte) *original {
	if src == nil {
		src = &original{data: make([]byte, len(data), minSnapshot<<sizeClass(len(data)))}
	}
	copy(src.data, data)
	return src
}
