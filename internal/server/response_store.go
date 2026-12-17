package server

import (
	"strings"
	"sync"
	"time"
)

const (
	defaultResponseStoreTTL = 30 * time.Minute
	defaultResponseStoreMax = 4096
)

type responseRecord struct {
	scope      string
	sessionKey string
	seq        uint64
	createdAt  time.Time
	expiresAt  time.Time
}

// responseStore maps a Responses API response id to the sticky session key
// that served it, so previous_response_id can continue the same conversation.
// Entries are scoped by API-key identity and bounded by TTL and size.
type responseStore struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	seq   uint64
	items map[string]responseRecord
	now   func() time.Time
}

func newResponseStore(ttl time.Duration, max int) *responseStore {
	if ttl <= 0 {
		ttl = defaultResponseStoreTTL
	}
	if max <= 0 {
		max = defaultResponseStoreMax
	}
	return &responseStore{
		ttl:   ttl,
		max:   max,
		items: map[string]responseRecord{},
		now:   time.Now,
	}
}

func responseStoreKey(scope, id string) string {
	return scope + "\x00" + id
}

func (s *responseStore) Put(scope, id, sessionKey string) {
	id = strings.TrimSpace(id)
	sessionKey = strings.TrimSpace(sessionKey)
	if id == "" || sessionKey == "" {
		return
	}
	mapKey := responseStoreKey(scope, id)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, rec := range s.items {
		if !now.Before(rec.expiresAt) {
			delete(s.items, k)
		}
	}
	if _, exists := s.items[mapKey]; !exists && len(s.items) >= s.max {
		var oldestKey string
		var oldestSeq uint64
		for k, rec := range s.items {
			if oldestKey == "" || rec.seq < oldestSeq {
				oldestKey, oldestSeq = k, rec.seq
			}
		}
		if oldestKey != "" {
			delete(s.items, oldestKey)
		}
	}
	s.seq++
	s.items[mapKey] = responseRecord{
		scope:      scope,
		sessionKey: sessionKey,
		seq:        s.seq,
		createdAt:  now,
		expiresAt:  now.Add(s.ttl),
	}
}

func (s *responseStore) Get(scope, id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false
	}
	mapKey := responseStoreKey(scope, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.items[mapKey]
	if !ok {
		return "", false
	}
	if !s.now().Before(rec.expiresAt) {
		delete(s.items, mapKey)
		return "", false
	}
	if rec.scope != scope {
		return "", false
	}
	return rec.sessionKey, true
}
