package pool

import (
	"context"
	"testing"
	"time"
)

func TestCacheAffinityRoundTripAndExpiry(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 1, "u1", "u2")
	if got := p.CacheAffinityUID(""); got != "" {
		t.Fatalf("empty key = %q, want empty", got)
	}
	p.RecordCacheAffinity("model+a", "u2")
	if got := p.CacheAffinityUID("model+a"); got != "u2" {
		t.Fatalf("affinity = %q, want u2", got)
	}
	// Expire the entry directly and make sure it is discarded.
	p.mu.Lock()
	rec := p.affinity["model+a"]
	rec.expiresAt = time.Now().Add(-time.Second)
	p.affinity["model+a"] = rec
	p.mu.Unlock()
	if got := p.CacheAffinityUID("model+a"); got != "" {
		t.Fatalf("expired affinity = %q, want empty", got)
	}
}

func TestCacheAffinityPreferredSelection(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 1, "u1", "u2")
	ctx := context.Background()
	p.RecordCacheAffinity("prefix", "u2")
	l, err := p.AcquireModelPinnedAffinity(ctx, nil, "", "", "", "u2", 0)
	if err != nil {
		t.Fatal(err)
	}
	uid := l.Acc.UID
	l.Release()
	if uid != "u2" {
		t.Fatalf("affinity picked %s, want u2", uid)
	}
	st := p.Stats()
	if st.CacheAffinityHits != 1 || st.CacheAffinityLookups != 1 {
		t.Fatalf("affinity stats = %+v", st)
	}

	// Tried account is excluded, so the affinity hint falls back normally.
	l2, err := p.AcquireModelPinnedAffinity(ctx, []string{"u2"}, "", "", "", "u2", 0)
	if err != nil {
		t.Fatal(err)
	}
	uid2 := l2.Acc.UID
	l2.Release()
	if uid2 != "u1" {
		t.Fatalf("fallback picked %s, want u1", uid2)
	}
	if got := p.Stats().CacheAffinityHits; got != 1 {
		t.Fatalf("fallback should not count a hit, got %d", got)
	}
}
