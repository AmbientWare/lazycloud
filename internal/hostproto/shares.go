package hostproto

import "sync"

// Shares counts the holders of one limit that each key may take only a
// share of.
type Shares[K comparable] struct {
	mu    sync.Mutex
	total int
	held  map[K]int
}

// Take holds one for key unless limit are held in all or share by key.
func (s *Shares[K]) Take(key K, limit, share int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= limit || s.held[key] >= share {
		return false
	}
	if s.held == nil {
		s.held = map[K]int{}
	}
	s.total++
	s.held[key]++
	return true
}

// Give returns one that Take held for key.
func (s *Shares[K]) Give(key K) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total--
	if s.held[key]--; s.held[key] == 0 {
		delete(s.held, key)
	}
}
