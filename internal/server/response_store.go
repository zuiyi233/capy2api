package server

import (
	"container/heap"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultResponseStoreTTL = 30 * time.Minute
	defaultResponseStoreMax = 4096

	responsePersistInterval = 5 * time.Second
)

type responseRecord struct {
	scope      string
	sessionKey string
	seq        uint64
	createdAt  time.Time
	expiresAt  time.Time
}

type responseItem struct {
	key  string
	rec  responseRecord
	elem *list.Element
}

type responseExpiryEntry struct {
	key       string
	seq       uint64
	expiresAt time.Time
}

type responseExpiryHeap []responseExpiryEntry

func (h responseExpiryHeap) Len() int { return len(h) }
func (h responseExpiryHeap) Less(i, j int) bool {
	if !h[i].expiresAt.Equal(h[j].expiresAt) {
		return h[i].expiresAt.Before(h[j].expiresAt)
	}
	return h[i].seq < h[j].seq
}
func (h responseExpiryHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *responseExpiryHeap) Push(x any) {
	*h = append(*h, x.(responseExpiryEntry))
}
func (h *responseExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

// responseStore maps a Responses API response id to the sticky session key
// that served it, so previous_response_id can continue the same conversation.
// Entries are scoped by API-key identity and bounded by TTL and size.
//
// Expiry is tracked in a min-heap and insertion order in a linked list, so
// cleanup and capacity eviction are O(log n) rather than the previous O(n)
// full-map scans on every Put.
type responseStore struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	seq   uint64
	items map[string]*responseItem
	order *list.List
	exp   responseExpiryHeap
	now   func() time.Time

	persistPath string
	dirty       bool
	gen         uint64
	saves       uint64
	lastSaveErr string
}

func newResponseStore(ttl time.Duration, max int) *responseStore {
	if ttl <= 0 {
		ttl = defaultResponseStoreTTL
	}
	if max <= 0 {
		max = defaultResponseStoreMax
	}
	s := &responseStore{
		ttl:   ttl,
		max:   max,
		items: map[string]*responseItem{},
		order: list.New(),
		now:   time.Now,
	}
	heap.Init(&s.exp)
	return s
}

func responseStoreKey(scope, id string) string {
	return scope + "\x00" + id
}

func (s *responseStore) removeItemLocked(it *responseItem) {
	if it == nil {
		return
	}
	delete(s.items, it.key)
	if it.elem != nil {
		s.order.Remove(it.elem)
		it.elem = nil
	}
}

func (s *responseStore) pruneExpiredLocked(now time.Time) {
	for s.exp.Len() > 0 && !now.Before(s.exp[0].expiresAt) {
		e := heap.Pop(&s.exp).(responseExpiryEntry)
		it := s.items[e.key]
		if it == nil {
			continue
		}
		if it.rec.seq == e.seq && !now.Before(it.rec.expiresAt) {
			s.removeItemLocked(it)
		}
	}
}

func (s *responseStore) evictOldestLocked() {
	front := s.order.Front()
	if front == nil {
		return
	}
	it, _ := front.Value.(*responseItem)
	s.removeItemLocked(it)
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
	s.pruneExpiredLocked(now)
	s.seq++
	rec := responseRecord{
		scope:      scope,
		sessionKey: sessionKey,
		seq:        s.seq,
		createdAt:  now,
		expiresAt:  now.Add(s.ttl),
	}
	if it := s.items[mapKey]; it != nil {
		it.rec = rec
		if it.elem != nil {
			s.order.MoveToBack(it.elem)
		}
		heap.Push(&s.exp, responseExpiryEntry{key: mapKey, seq: rec.seq, expiresAt: rec.expiresAt})
	} else {
		if s.max > 0 && len(s.items) >= s.max {
			s.evictOldestLocked()
		}
		it = &responseItem{key: mapKey, rec: rec}
		it.elem = s.order.PushBack(it)
		s.items[mapKey] = it
		heap.Push(&s.exp, responseExpiryEntry{key: mapKey, seq: rec.seq, expiresAt: rec.expiresAt})
	}
	s.dirty = true
	s.gen++
}

func (s *responseStore) Get(scope, id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false
	}
	mapKey := responseStoreKey(scope, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.items[mapKey]
	if it == nil {
		return "", false
	}
	if !s.now().Before(it.rec.expiresAt) {
		s.removeItemLocked(it)
		s.dirty = true
		s.gen++
		return "", false
	}
	if it.rec.scope != scope {
		return "", false
	}
	return it.rec.sessionKey, true
}

type persistedResponseEntry struct {
	Scope      string    `json:"scope"`
	ID         string    `json:"id"`
	SessionKey string    `json:"session_key"`
	Seq        uint64    `json:"seq"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type persistedResponseTable struct {
	Version int                      `json:"version"`
	SavedAt time.Time                `json:"saved_at"`
	Entries []persistedResponseEntry `json:"entries"`
}

// SetPersistPath attaches a file path for response mappings and loads any
// existing snapshot. Missing/corrupt snapshots are non-fatal.
func (s *responseStore) SetPersistPath(path string) {
	if path == "" {
		return
	}
	s.mu.Lock()
	s.persistPath = path
	s.mu.Unlock()
	if err := s.LoadFromFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("responses: load %s: %v", path, err)
	}
}

// LoadFromFile restores unexpired response mappings and rebuilds indexes.
func (s *responseStore) LoadFromFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var tbl persistedResponseTable
	if err := json.Unmarshal(b, &tbl); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	now := s.now()
	entries := make([]persistedResponseEntry, 0, len(tbl.Entries))
	for _, e := range tbl.Entries {
		if e.ID == "" || e.SessionKey == "" || !now.Before(e.ExpiresAt) {
			continue
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Seq != entries[j].Seq {
			return entries[i].Seq < entries[j].Seq
		}
		return entries[i].ID < entries[j].ID
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = map[string]*responseItem{}
	s.order = list.New()
	s.exp = responseExpiryHeap{}
	heap.Init(&s.exp)
	s.seq = 0
	for _, e := range entries {
		mapKey := responseStoreKey(e.Scope, e.ID)
		if it := s.items[mapKey]; it != nil {
			s.removeItemLocked(it)
		}
		if s.max > 0 && len(s.items) >= s.max {
			s.evictOldestLocked()
		}
		if e.Seq > s.seq {
			s.seq = e.Seq
		}
		seq := e.Seq
		if seq == 0 {
			s.seq++
			seq = s.seq
		}
		it := &responseItem{
			key: mapKey,
			rec: responseRecord{
				scope:      e.Scope,
				sessionKey: e.SessionKey,
				seq:        seq,
				createdAt:  e.CreatedAt,
				expiresAt:  e.ExpiresAt,
			},
		}
		it.elem = s.order.PushBack(it)
		s.items[mapKey] = it
		heap.Push(&s.exp, responseExpiryEntry{key: mapKey, seq: seq, expiresAt: e.ExpiresAt})
	}
	s.dirty = false
	return nil
}

// SaveToFile atomically writes a snapshot of unexpired mappings.
func (s *responseStore) SaveToFile(path string) error {
	if path == "" {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	entries := make([]persistedResponseEntry, 0, len(s.items))
	for _, it := range s.items {
		if it == nil {
			continue
		}
		// Split the internal map key back to scope and id: it is scope \x00 id,
		// and response ids never contain NUL bytes.
		scope, id, ok := strings.Cut(it.key, "\x00")
		if !ok {
			continue
		}
		entries = append(entries, persistedResponseEntry{
			Scope:      scope,
			ID:         id,
			SessionKey: it.rec.sessionKey,
			Seq:        it.rec.seq,
			CreatedAt:  it.rec.createdAt,
			ExpiresAt:  it.rec.expiresAt,
		})
	}
	gen := s.gen
	s.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].Seq < entries[j].Seq })

	b, err := json.Marshal(persistedResponseTable{Version: 1, SavedAt: now.UTC(), Entries: entries})
	if err != nil {
		s.setSaveError(err)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.setSaveError(err)
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		s.setSaveError(err)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		s.setSaveError(err)
		return err
	}
	s.mu.Lock()
	if s.gen == gen {
		s.dirty = false
	}
	s.saves++
	s.lastSaveErr = ""
	s.mu.Unlock()
	return nil
}

func (s *responseStore) setSaveError(err error) {
	s.mu.Lock()
	if err != nil {
		s.lastSaveErr = err.Error()
		s.dirty = true
	}
	s.mu.Unlock()
}

// RunPersister periodically flushes dirty response mappings and flushes once
// more on shutdown.
func (s *responseStore) RunPersister(ctx context.Context) {
	ticker := time.NewTicker(responsePersistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.saveIfDirty()
			return
		case <-ticker.C:
			s.saveIfDirty()
		}
	}
}

func (s *responseStore) saveIfDirty() {
	s.mu.Lock()
	path := s.persistPath
	dirty := s.dirty
	s.mu.Unlock()
	if path == "" || !dirty {
		return
	}
	if err := s.SaveToFile(path); err != nil {
		log.Printf("responses: save %s: %v", path, err)
	}
}
