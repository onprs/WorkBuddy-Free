package scheduler

import (
	"errors"
	"testing"
	"time"
)

func TestRoundRobinCapacityAndRelease(t *testing.T) {
	p := New()
	now := time.Now()
	candidates := []Candidate{{ID: "a"}, {ID: "b"}}
	limits := Limits{Strategy: RoundRobin, Global: 2, Account: 1}
	for _, want := range []string{"a", "b", "a"} {
		id, release, _, err := p.Acquire(now, candidates, [32]byte{}, limits)
		if id != want || err != nil {
			t.Fatalf("分配=%q, %v；期待 %q", id, err, want)
		}
		release()
	}
	_, a, _, _ := p.Acquire(now, candidates, [32]byte{}, limits)
	_, b, _, _ := p.Acquire(now, candidates, [32]byte{}, limits)
	if _, _, _, err := p.Acquire(now, candidates, [32]byte{}, limits); !errors.Is(err, ErrCapacity) {
		t.Fatalf("总并发限制: %v", err)
	}
	a()
	a()
	b()
	if total, counts := p.Snapshot(); total != 0 || len(counts) != 0 {
		t.Fatalf("释放后=%d %v", total, counts)
	}
}

func TestLeastConnectionsAndStickyCooldown(t *testing.T) {
	p := New()
	now := time.Now()
	candidates := []Candidate{{ID: "a"}, {ID: "b"}}
	key := [32]byte{1}
	limits := Limits{Strategy: LeastConnections, Global: 4, Account: 2}
	id, first, _, err := p.Acquire(now, candidates, key, limits)
	if err != nil || id != "a" {
		t.Fatal(id, err)
	}
	id, second, _, err := p.Acquire(now, candidates, [32]byte{}, limits)
	if err != nil || id != "b" {
		t.Fatal(id, err)
	}
	second()
	id, third, _, err := p.Acquire(now, candidates, key, limits)
	if err != nil || id != "a" {
		t.Fatal(id, err)
	}
	third()
	first()
	candidates[0].ReadyAt = now.Add(time.Minute)
	if _, _, retry, err := p.Acquire(now, candidates, key, limits); !errors.Is(err, ErrCooling) || !retry.Equal(candidates[0].ReadyAt) {
		t.Fatalf("粘性账号冷却状态未保留：%v %v", retry, err)
	}
	if _, _, _, err := p.Acquire(now, candidates[1:], key, limits); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("已有会话被静默改派：%v", err)
	}
}
