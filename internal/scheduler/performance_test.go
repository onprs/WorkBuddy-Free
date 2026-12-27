package scheduler

import (
	"testing"
	"time"
)

func BenchmarkAcquireRoundRobin32Accounts(b *testing.B) {
	pool := New()
	candidates := make([]Candidate, 32)
	for i := range candidates {
		candidates[i].ID = string(rune('a' + i))
	}
	limits := Limits{Strategy: RoundRobin, Global: 64, Account: 4}
	now := time.Unix(1_700_000_000, 0)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, release, _, err := pool.Acquire(now, candidates, [32]byte{}, limits)
			if err != nil {
				b.Fatal(err)
			}
			release()
		}
	})
}
