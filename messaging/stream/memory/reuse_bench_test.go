package memory

import (
	"strconv"
	"testing"
)

// Isolate allocation and copying, including the cold miss outside the lock.
// Stream timer behavior is covered separately with testing/synctest.
func BenchmarkSnapshotReuse(b *testing.B) {
	for _, size := range []int{1024, 32768, 65536, 131072, 262144} {
		data := make([]byte, size)
		for _, state := range []string{"cold", "warm"} {
			b.Run(state+"/"+strconv.Itoa(size), func(b *testing.B) {
				var p snapshots
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					if state == "cold" {
						p = snapshots{}
					}
					buf := copyOriginal(p.reserve(size), data)
					p.release(buf)
				}
			})
		}
	}
}
