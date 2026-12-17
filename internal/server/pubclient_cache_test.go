package server

import (
	"fmt"
	"testing"
	"time"

	"capy2api/internal/config"
)

func TestPublicClientCacheIsBoundedAndEvicts(t *testing.T) {
	cfg := config.Defaults()
	s := &Server{cfg: cfg}
	first := s.publicClient("key-0")
	if len(s.pubClients) != 1 {
		t.Fatalf("cache size = %d, want 1", len(s.pubClients))
	}
	s.EvictPublicClient("key-0")
	if len(s.pubClients) != 0 {
		t.Fatalf("EvictPublicClient left %d entries", len(s.pubClients))
	}
	for i := 0; i < pubClientMax+8; i++ {
		_ = s.publicClient(fmt.Sprintf("key-%d-%d", i, time.Now().UnixNano()))
	}
	if len(s.pubClients) > pubClientMax {
		t.Fatalf("cache grew to %d, max %d", len(s.pubClients), pubClientMax)
	}

	// Idle entries past TTL are replaced with a fresh client.
	now := time.Now()
	s.pubMu.Lock()
	s.pubClients["stale-key"] = &pubClientEntry{
		client:   first,
		apiKey:   "stale-key",
		lastUsed: now.Add(-2 * pubClientTTL),
	}
	s.pubMu.Unlock()
	replacement := s.publicClient("stale-key")
	if replacement == first {
		t.Fatal("stale cached client was reused past TTL")
	}
	if len(s.pubClients) > pubClientMax {
		t.Fatalf("cache exceeded bound after stale replacement: %d", len(s.pubClients))
	}
}
