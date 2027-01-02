package main

import (
	"sync"
	"time"
)

// The zero value starts full. Callers serialise updates with their own lock.
type joinBudget struct {
	last time.Time
	left float64
}

func (b *joinBudget) allow(now time.Time, burst, rate float64) bool {
	if b.last.IsZero() {
		b.left = burst
	} else {
		b.left = min(burst, b.left+max(0, now.Sub(b.last).Seconds())*rate)
	}
	b.last = now
	if b.left < 1 {
		return false
	}
	b.left--
	return true
}

type sourceLimits struct {
	mu        sync.Mutex
	buckets   map[string]joinBudget
	nextSweep time.Time
}

// Bound memory even with many distinct sources. Only use the transport address.
func (s *sourceLimits) allow(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.buckets == nil {
		s.buckets = make(map[string]joinBudget)
	}
	if !now.Before(s.nextSweep) {
		for key, b := range s.buckets {
			if now.Sub(b.last) >= 10*time.Second {
				delete(s.buckets, key)
			}
		}
		s.nextSweep = now.Add(time.Second)
	}
	b, exists := s.buckets[ip]
	if !exists && len(s.buckets) >= 4096 {
		return false
	}
	ok := b.allow(now, 20, 4)
	s.buckets[ip] = b
	return ok
}
