package scheduler

import (
	"container/list"
	"errors"
	"sync"
	"time"
)

var (
	ErrUnavailable = errors.New("no eligible account")
	ErrCapacity    = errors.New("concurrency limit reached")
	ErrCooling     = errors.New("eligible account is cooling down")
)

const (
	RoundRobin       = "round_robin"
	LeastConnections = "least_connections"
	ExpiryFirst      = "expiry_first"
	QuotaWeighted    = "quota_weighted"

	StickyFailover = "failover"
	StickyStrict   = "strict"

	maxSessions = 4096
	sessionTTL  = 30 * time.Minute
)

type Limits struct {
	Strategy   string
	StickyMode string
	Global     int
	Account    int
}

type Candidate struct {
	ID             string
	ReadyAt        time.Time
	Exhausted      bool
	QuotaRemaining *float64
	QuotaResetAt   int64
}

type session struct {
	key     [32]byte
	account string
	expires time.Time
}

type Pool struct {
	mu      sync.Mutex
	active  map[string]int
	total   int
	cursor  uint64
	weights map[string]float64
	sticky  map[[32]byte]*list.Element
	ordered list.List
}

func New() *Pool {
	return &Pool{
		active:  make(map[string]int),
		weights: make(map[string]float64),
		sticky:  make(map[[32]byte]*list.Element),
	}
}

// Acquire 不排队、不重放。粘性会话默认（failover）在原账号失效/禁用/耗尽或退出候选时自动解绑重选，
// strict 模式下保留绑定直到 TTL 过期。
func (p *Pool) Acquire(now time.Time, candidates []Candidate, key [32]byte, limits Limits) (string, func(), time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(candidates) == 0 {
		return "", nil, time.Time{}, ErrUnavailable
	}
	if p.total >= limits.Global {
		return "", nil, time.Time{}, ErrCapacity
	}
	for element := p.ordered.Back(); element != nil; element = p.ordered.Back() {
		if element.Value.(session).expires.After(now) {
			break
		}
		p.removeSession(element)
	}
	if key != ([32]byte{}) {
		if element := p.sticky[key]; element != nil {
			bound := element.Value.(session)
			found := false
			for _, candidate := range candidates {
				if candidate.ID != bound.account {
					continue
				}
				found = true
				if candidate.Exhausted && limits.StickyMode != StickyStrict {
					p.removeSession(element)
					break
				}
				if candidate.ReadyAt.After(now) {
					return "", nil, candidate.ReadyAt, ErrCooling
				}
				if p.active[candidate.ID] >= limits.Account {
					return "", nil, time.Time{}, ErrCapacity
				}
				return p.reserve(now, candidate.ID, key)
			}
			if !found {
				if limits.StickyMode == StickyStrict {
					// strict 模式下保留绑定直到过期，不迁移已有会话。
					return "", nil, time.Time{}, ErrUnavailable
				}
				p.removeSession(element)
			}
		}
	}
	best, earliest, busy := p.selectCandidate(now, candidates, limits)
	if best < 0 {
		if busy {
			return "", nil, time.Time{}, ErrCapacity
		}
		return "", nil, earliest, ErrCooling
	}
	p.cursor = uint64(best + 1)
	return p.reserve(now, candidates[best].ID, key)
}

func (p *Pool) selectCandidate(now time.Time, candidates []Candidate, limits Limits) (int, time.Time, bool) {
	start := int(p.cursor % uint64(len(candidates)))
	if limits.Strategy == QuotaWeighted {
		return p.selectQuotaWeighted(now, candidates, limits, start)
	}
	nowUnix := now.Unix()
	best := -1
	var earliest time.Time
	busy := false
	for offset := range candidates {
		index := (start + offset) % len(candidates)
		candidate := candidates[index]
		if candidate.ReadyAt.After(now) {
			if earliest.IsZero() || candidate.ReadyAt.Before(earliest) {
				earliest = candidate.ReadyAt
			}
			continue
		}
		if p.active[candidate.ID] >= limits.Account {
			busy = true
			continue
		}
		switch limits.Strategy {
		case LeastConnections:
			if best < 0 || p.active[candidate.ID] < p.active[candidates[best].ID] {
				best = index
			}
		case ExpiryFirst:
			if best < 0 || p.betterExpiry(candidate, candidates[best], nowUnix) {
				best = index
			}
		default:
			best = index
			return best, earliest, busy
		}
	}
	return best, earliest, busy
}

func (p *Pool) betterExpiry(cand, current Candidate, nowUnix int64) bool {
	candValid := cand.QuotaResetAt > nowUnix
	currValid := current.QuotaResetAt > nowUnix
	if candValid != currValid {
		return candValid
	}
	if candValid && cand.QuotaResetAt != current.QuotaResetAt {
		return cand.QuotaResetAt < current.QuotaResetAt
	}
	return p.active[cand.ID] < p.active[current.ID]
}

func (p *Pool) selectQuotaWeighted(now time.Time, candidates []Candidate, limits Limits, start int) (int, time.Time, bool) {
	var earliest time.Time
	busy := false
	readyCount := 0
	var knownSum float64
	knownCount := 0
	for offset := range candidates {
		index := (start + offset) % len(candidates)
		candidate := candidates[index]
		if candidate.ReadyAt.After(now) {
			if earliest.IsZero() || candidate.ReadyAt.Before(earliest) {
				earliest = candidate.ReadyAt
			}
			continue
		}
		if p.active[candidate.ID] >= limits.Account {
			busy = true
			continue
		}
		readyCount++
		if candidate.QuotaRemaining != nil && *candidate.QuotaRemaining > 0 {
			knownSum += *candidate.QuotaRemaining
			knownCount++
		}
	}
	if readyCount == 0 {
		return -1, earliest, busy
	}
	defaultWeight := 1.0
	if knownCount > 0 {
		defaultWeight = knownSum / float64(knownCount)
	}
	if len(p.weights) > maxSessions {
		clear(p.weights)
	}
	var totalWeight float64
	best := -1
	var bestWeight float64
	for offset := range candidates {
		index := (start + offset) % len(candidates)
		candidate := candidates[index]
		if candidate.ReadyAt.After(now) || p.active[candidate.ID] >= limits.Account {
			continue
		}
		w := defaultWeight
		if candidate.QuotaRemaining != nil {
			if *candidate.QuotaRemaining > 0 {
				w = *candidate.QuotaRemaining
			} else {
				w = 1e-6
			}
		}
		p.weights[candidate.ID] += w
		totalWeight += w
		cw := p.weights[candidate.ID]
		if best < 0 || cw > bestWeight || (cw == bestWeight && p.active[candidate.ID] < p.active[candidates[best].ID]) {
			best = index
			bestWeight = cw
		}
	}
	if best >= 0 {
		p.weights[candidates[best].ID] -= totalWeight
		for _, candidate := range candidates {
			if candidate.ReadyAt.After(now) || p.active[candidate.ID] >= limits.Account {
				continue
			}
			if p.weights[candidate.ID] > totalWeight {
				p.weights[candidate.ID] = totalWeight
			} else if p.weights[candidate.ID] < -totalWeight {
				p.weights[candidate.ID] = -totalWeight
			}
		}
	}
	return best, earliest, busy
}

// Unbind 解除指定粘性会话的账号绑定；accountID 非空时仅在仍绑定该账号时解除。
func (p *Pool) Unbind(key [32]byte, accountID string) {
	if key == ([32]byte{}) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	element := p.sticky[key]
	if element == nil {
		return
	}
	if accountID != "" && element.Value.(session).account != accountID {
		return
	}
	p.removeSession(element)
}

// UnbindAccount 解除所有绑定到指定账号的粘性会话。
func (p *Pool) UnbindAccount(accountID string) {
	if accountID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for element := p.ordered.Front(); element != nil; {
		next := element.Next()
		if element.Value.(session).account == accountID {
			p.removeSession(element)
		}
		element = next
	}
}

func (p *Pool) reserve(now time.Time, id string, key [32]byte) (string, func(), time.Time, error) {
	p.active[id]++
	p.total++
	if key != ([32]byte{}) {
		value := session{key: key, account: id, expires: now.Add(sessionTTL)}
		if element := p.sticky[key]; element != nil {
			element.Value = value
			p.ordered.MoveToFront(element)
		} else {
			if len(p.sticky) >= maxSessions {
				p.removeSession(p.ordered.Back())
			}
			p.sticky[key] = p.ordered.PushFront(value)
		}
	}
	var once sync.Once
	return id, func() {
		once.Do(func() {
			p.mu.Lock()
			p.active[id]--
			if p.active[id] == 0 {
				delete(p.active, id)
			}
			p.total--
			p.mu.Unlock()
		})
	}, time.Time{}, nil
}

func (p *Pool) removeSession(element *list.Element) {
	delete(p.sticky, element.Value.(session).key)
	p.ordered.Remove(element)
}

func (p *Pool) Snapshot() (int, map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	counts := make(map[string]int, len(p.active))
	for id, count := range p.active {
		counts[id] = count
	}
	return p.total, counts
}
