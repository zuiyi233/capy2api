package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func newHubLifecycleServer(t *testing.T, ack bool) (*httptest.Server, *atomic.Int32, chan []string) {
	t.Helper()
	var subs atomic.Int32
	unsubs := make(chan []string, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var msg struct {
				Type   string   `json:"type"`
				Scopes []string `json:"scopes"`
			}
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch msg.Type {
			case "subscribe":
				subs.Add(1)
				if ack {
					raw, _ := json.Marshal(map[string]any{"type": "subscribed", "scopes": msg.Scopes})
					_ = c.Write(context.Background(), websocket.MessageText, raw)
				}
			case "unsubscribe":
				select {
				case unsubs <- msg.Scopes:
				default:
				}
			}
		}
	}))
	return srv, &subs, unsubs
}

func TestHubDelayedUnsubscribeAndGraceReuse(t *testing.T) {
	srv, subs, unsubs := newHubLifecycleServer(t, true)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	hub := NewHub(wsURL, func(context.Context) (string, error) { return "jwt", nil })
	defer hub.Close()
	hub.SetUnsubscribeDelay(120 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sub, err := hub.Subscribe(ctx, "jam_a")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	sub.Cancel()
	if got := hub.Stats().Subscriptions; got != 0 {
		t.Fatalf("local subscriptions after cancel = %d", got)
	}
	select {
	case scopes := <-unsubs:
		t.Fatalf("unsubscribe sent before grace delay: %v", scopes)
	case <-time.After(35 * time.Millisecond):
	}

	// Re-subscribing inside the grace window must reuse the existing upstream
	// scope and cancel the pending unsubscribe timer.
	sub2, err := hub.Subscribe(ctx, "jam_a")
	if err != nil {
		t.Fatalf("re-subscribe: %v", err)
	}
	if got := subs.Load(); got != 1 {
		t.Fatalf("subscribe frames after grace reuse = %d, want 1", got)
	}
	select {
	case scopes := <-unsubs:
		t.Fatalf("unsubscribe sent during active reuse: %v", scopes)
	case <-time.After(160 * time.Millisecond):
	}
	sub2.Cancel()
	select {
	case scopes := <-unsubs:
		if len(scopes) != 1 || scopes[0] != "jam:jam_a" {
			t.Fatalf("unsubscribe scopes = %v, want [jam:jam_a]", scopes)
		}
	case <-time.After(time.Second):
		t.Fatal("delayed unsubscribe was not sent")
	}
	stats := hub.Stats()
	if stats.Unsubscribes != 1 || stats.UnsubscribeErrors != 0 {
		t.Fatalf("hub stats after unsubscribe = %+v", stats)
	}

	// After cleanup the jam subscription state is gone, so the next subscriber
	// sends a fresh subscribe frame.
	sub3, err := hub.Subscribe(ctx, "jam_a")
	if err != nil {
		t.Fatalf("subscribe after cleanup: %v", err)
	}
	if got := subs.Load(); got != 2 {
		t.Fatalf("subscribe frames after cleanup = %d, want 2", got)
	}
	sub3.Cancel()
	select {
	case <-unsubs:
	case <-time.After(time.Second):
		t.Fatal("second delayed unsubscribe was not sent")
	}
}

func TestHubTimeoutAndLimitsAndCloseCleanup(t *testing.T) {
	srv, _, _ := newHubLifecycleServer(t, false)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	hub := NewHub(wsURL, func(context.Context) (string, error) { return "jwt", nil })
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	_, err := hub.Subscribe(ctx, "jam_timeout")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout subscribe err = %v, want deadline exceeded", err)
	}
	if got := hub.Stats().SubscribeTimeouts; got != 1 {
		t.Fatalf("subscribe timeouts = %d, want 1", got)
	}
	hub.Close()

	srv2, _, unsubs2 := newHubLifecycleServer(t, true)
	defer srv2.Close()
	wsURL2 := "ws" + strings.TrimPrefix(srv2.URL, "http")
	hub2 := NewHub(wsURL2, func(context.Context) (string, error) { return "jwt", nil })
	hub2.SetUnsubscribeDelay(time.Second)
	hub2.subLimitPerJam = 1
	hub2.subLimitTotal = 2
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	s1, err := hub2.Subscribe(ctx2, "jam_l1")
	if err != nil {
		t.Fatalf("subscribe jam_l1: %v", err)
	}
	if _, err := hub2.Subscribe(ctx2, "jam_l1"); !errors.Is(err, ErrHubSubscriptionLimit) {
		t.Fatalf("per-jam limit err = %v, want ErrHubSubscriptionLimit", err)
	}
	s2, err := hub2.Subscribe(ctx2, "jam_l2")
	if err != nil {
		t.Fatalf("subscribe jam_l2: %v", err)
	}
	if _, err := hub2.Subscribe(ctx2, "jam_l3"); !errors.Is(err, ErrHubSubscriptionLimit) {
		t.Fatalf("total limit err = %v, want ErrHubSubscriptionLimit", err)
	}
	if got := hub2.Stats().SubscriptionLimits; got != 2 {
		t.Fatalf("limit rejects = %d, want 2", got)
	}
	s1.Cancel()
	s2.Cancel()
	hub2.Close()
	hub2.mu.Lock()
	remaining := len(hub2.unsubTimers)
	hub2.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("unsubscribe timers after Close = %d, want 0", remaining)
	}
	select {
	case scopes := <-unsubs2:
		t.Fatalf("Close sent unsubscribe despite shutdown: %v", scopes)
	case <-time.After(80 * time.Millisecond):
	}
}
