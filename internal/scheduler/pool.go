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
	maxSessions      = 4096
	sessionTTL       = 30 * time.Minute
)

type Limits struct {
	Strategy string
	Global   int
	Account  int
}

type Candidate struct {
	ID      string
	ReadyAt time.Time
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
	sticky  map[[32]byte]*list.Element
	ordered list.List
}

func New() *Pool {
	return &Pool{active: make(map[string]int), sticky: make(map[[32]byte]*list.Element)}
}

// Acquire 不排队、不重放。已有粘性会话在原账号冷却或繁忙时返回该状态。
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
	if element := p.sticky[key]; element != nil {
		bound := element.Value.(session)
		for _, candidate := range candidates {
			if candidate.ID != bound.account {
				continue
			}
			if candidate.ReadyAt.After(now) {
				return "", nil, candidate.ReadyAt, ErrCooling
			}
			if p.active[candidate.ID] >= limits.Account {
				return "", nil, time.Time{}, ErrCapacity
			}
			return p.reserve(now, candidate.ID, key)
		}
		// 保留绑定直到过期；临时禁用或失去模型权限时不迁移已有会话。
		return "", nil, time.Time{}, ErrUnavailable
	}
	start := int(p.cursor % uint64(len(candidates)))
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
		if best < 0 || p.active[candidate.ID] < p.active[candidates[best].ID] {
			best = index
		}
		if limits.Strategy != LeastConnections {
			break
		}
	}
	if best < 0 {
		if busy {
			return "", nil, time.Time{}, ErrCapacity
		}
		return "", nil, earliest, ErrCooling
	}
	p.cursor = uint64(best + 1)
	return p.reserve(now, candidates[best].ID, key)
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
