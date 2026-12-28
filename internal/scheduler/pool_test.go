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
	// strict 模式下原绑定账号退出候选时保持绑定并返回 ErrUnavailable
	strictLimits := limits
	strictLimits.StickyMode = StickyStrict
	if _, _, _, err := p.Acquire(now, candidates[1:], key, strictLimits); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("strict 模式已有会话被静默改派：%v", err)
	}
	// 默认 failover 模式下原绑定账号退出候选（禁用/失效/耗尽）时自动解绑并重选
	id, failoverRel, _, err := p.Acquire(now, candidates[1:], key, limits)
	if err != nil || id != "b" {
		t.Fatalf("failover 模式未自动切换：id=%q err=%v", id, err)
	}
	failoverRel()
	// failover 模式下原绑定账号明确标记 Exhausted（即使带 ReadyAt）也自动解绑切换
	candidates = []Candidate{{ID: "a"}, {ID: "b", ReadyAt: now.Add(time.Minute), Exhausted: true}}
	id, exhaustedRel, _, err := p.Acquire(now, candidates, key, limits)
	if err != nil || id != "a" {
		t.Fatalf("failover 模式耗尽账号未自动解绑：id=%q err=%v", id, err)
	}
	exhaustedRel()
}

func TestExpiryFirstScheduling(t *testing.T) {
	p := New()
	now := time.Unix(1_700_000_000, 0)
	limits := Limits{Strategy: ExpiryFirst, Global: 10, Account: 2}
	candidates := []Candidate{
		{ID: "unknown", QuotaResetAt: 0},
		{ID: "later", QuotaResetAt: now.Add(72 * time.Hour).Unix()},
		{ID: "soon-1", QuotaResetAt: now.Add(24 * time.Hour).Unix()},
		{ID: "soon-2", QuotaResetAt: now.Add(24 * time.Hour).Unix()},
	}
	// 同为最早到期的 soon-1 与 soon-2 应交替轮转，不触碰 later 与 unknown
	got := make([]string, 0, 4)
	for range 4 {
		id, rel, _, err := p.Acquire(now, candidates, [32]byte{}, limits)
		if err != nil {
			t.Fatalf("Acquire failed: %v", err)
		}
		got = append(got, id)
		rel()
	}
	want := []string{"soon-1", "soon-2", "soon-1", "soon-2"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expiry_first sequence = %v, want %v", got, want)
		}
	}
	// 最早到期组全部占满并发后，回退至次早到期账号 later
	id1, r1, _, _ := p.Acquire(now, candidates, [32]byte{}, limits)
	id2, r2, _, _ := p.Acquire(now, candidates, [32]byte{}, limits)
	id3, r3, _, _ := p.Acquire(now, candidates, [32]byte{}, limits)
	id4, r4, _, _ := p.Acquire(now, candidates, [32]byte{}, limits)
	id5, r5, _, err := p.Acquire(now, candidates, [32]byte{}, limits)
	if err != nil || id5 != "later" {
		t.Fatalf("expected fallback to later after soon group full: got %q (%v), prior=%v", id5, err, []string{id1, id2, id3, id4})
	}
	r1()
	r2()
	r3()
	r4()
	r5()
}

func TestQuotaWeightedScheduling(t *testing.T) {
	p := New()
	now := time.Unix(1_700_000_000, 0)
	limits := Limits{Strategy: QuotaWeighted, Global: 10, Account: 2}
	q300, q100 := 300.0, 100.0
	candidates := []Candidate{
		{ID: "high", QuotaRemaining: &q300},
		{ID: "low", QuotaRemaining: &q100},
	}
	counts := map[string]int{}
	for range 40 {
		id, rel, _, err := p.Acquire(now, candidates, [32]byte{}, limits)
		if err != nil {
			t.Fatalf("Acquire failed: %v", err)
		}
		counts[id]++
		rel()
	}
	if counts["high"] != 30 || counts["low"] != 10 {
		t.Fatalf("quota_weighted distribution = %v, want high=30 low=10", counts)
	}
}

func TestUnbindAndUnbindAccount(t *testing.T) {
	p := New()
	now := time.Now()
	limits := Limits{Strategy: RoundRobin, StickyMode: StickyStrict, Global: 4, Account: 2}
	candidates := []Candidate{{ID: "a"}, {ID: "b"}}
	k1 := [32]byte{1}
	k2 := [32]byte{2}
	id, rel, _, err := p.Acquire(now, candidates, k1, limits)
	if err != nil || id != "a" {
		t.Fatalf("k1 acquire: %q %v", id, err)
	}
	rel()
	p.Unbind(k1, "b") // 账号不匹配时不解绑
	if _, _, _, err := p.Acquire(now, candidates[1:], k1, limits); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("mismatched Unbind unexpectedly removed binding: %v", err)
	}
	p.Unbind(k1, "a")
	id, rel, _, err = p.Acquire(now, candidates[1:], k1, limits)
	if err != nil || id != "b" {
		t.Fatalf("after Unbind expected b, got %q %v", id, err)
	}
	rel()
	id, rel, _, err = p.Acquire(now, []Candidate{{ID: "b"}}, k2, limits)
	if err != nil || id != "b" {
		t.Fatalf("k2 acquire: %q %v", id, err)
	}
	rel()
	p.UnbindAccount("b")
	id, rel, _, err = p.Acquire(now, []Candidate{{ID: "a"}}, k2, limits)
	if err != nil || id != "a" {
		t.Fatalf("after UnbindAccount expected a, got %q %v", id, err)
	}
	rel()
}
