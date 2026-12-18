package pool

import (
	"context"
	"fmt"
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

func TestCacheAffinityStrictCapAndLRU(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 1, "u1")
	for i := 0; i < cacheAffinityMaxEntries+120; i++ {
		p.RecordCacheAffinity(fmt.Sprintf("prefix-%04d", i), "u1")
	}
	p.mu.Lock()
	n, orderN := len(p.affinity), p.affinityOrder.Len()
	_, oldestPresent := p.affinity["prefix-0000"]
	_, newestPresent := p.affinity[fmt.Sprintf("prefix-%04d", cacheAffinityMaxEntries+119)]
	p.mu.Unlock()
	if n != cacheAffinityMaxEntries || orderN != cacheAffinityMaxEntries {
		t.Fatalf("affinity size=%d order=%d, want %d", n, orderN, cacheAffinityMaxEntries)
	}
	if oldestPresent || !newestPresent {
		t.Fatalf("LRU eviction wrong: oldest=%v newest=%v", oldestPresent, newestPresent)
	}
	// Touch the oldest surviving entry; it must survive the next eviction.
	p.RecordCacheAffinity("prefix-0001", "u1")
	p.CacheAffinityUID("prefix-0001")
	p.RecordCacheAffinity("prefix-new", "u1")
	if p.CacheAffinityUID("prefix-0001") != "u1" {
		t.Fatal("recently touched affinity entry was evicted")
	}
}

func TestCacheAffinityLoadGuard(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1", "u2")
	cand := &scored{inFlight: 1, limit: 2}
	other := &scored{inFlight: 0, limit: 2}
	if p.affinityLoadAcceptable(cand, []*scored{cand, other}) {
		t.Fatal("affinity should yield to an idle account at >=75% cap")
	}
	other.inFlight = 1
	if !p.affinityLoadAcceptable(cand, []*scored{cand, other}) {
		t.Fatal("affinity should stay when alternatives have no headroom advantage")
	}
	cand.inFlight = 0
	if !p.affinityLoadAcceptable(cand, []*scored{cand, other}) {
		t.Fatal("idle affinity account should always be preferred")
	}
}
