package realtime

import (
	"sync"
	"testing"
	"time"
)

func TestDispatchDropsSlowSubscriberWithoutBlocking(t *testing.T) {
	h := NewHub("wss://example.invalid", nil)
	var slowCallbacks int
	var cbMu sync.Mutex
	h.SetOnSlowDrop(func() {
		cbMu.Lock()
		slowCallbacks++
		cbMu.Unlock()
	})
	// A one-slot queue plus no reader simulates a stalled consumer.
	slow := &hubSub{id: 1, jam: "jam_slow", ch: make(chan Delta, 1), lost: make(chan struct{}), hub: h}
	fast := &hubSub{id: 2, jam: "jam_slow", ch: make(chan Delta, 8), lost: make(chan struct{}), hub: h}
	h.subs["jam_slow"] = map[int]*hubSub{slow.id: slow, fast.id: fast}

	done := make(chan struct{})
	go func() {
		h.dispatch(Delta{JamID: "jam_slow", Type: "llm-event", EventID: "e1"})
		h.dispatch(Delta{JamID: "jam_slow", Type: "llm-event", EventID: "e2"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("dispatch blocked on slow subscriber")
	}
	select {
	case <-slow.Lost():
	default:
		t.Fatal("slow subscriber was not marked lost")
	}
	if got := len(fast.Deltas()); got != 2 {
		t.Fatalf("fast subscriber received %d deltas, want 2", got)
	}
	st := h.Stats()
	if st.Subscriptions != 1 || st.SlowDrops != 1 {
		t.Fatalf("hub stats = %+v, want one subscription and one slow drop", st)
	}
	if _, ok := h.subs["jam_slow"][slow.id]; ok {
		t.Fatal("slow subscriber still registered")
	}
	if _, ok := h.subs["jam_slow"][fast.id]; !ok {
		t.Fatal("fast subscriber was dropped")
	}
	cbMu.Lock()
	gotCallbacks := slowCallbacks
	cbMu.Unlock()
	if gotCallbacks != 1 {
		t.Fatalf("slow-drop callback fired %d times, want 1", gotCallbacks)
	}
}
