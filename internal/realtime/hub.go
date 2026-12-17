package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// ErrHubClosed is returned once a Hub has been shut down.
var ErrHubClosed = errors.New("realtime: hub closed")

type hubSub struct {
	id   int
	jam  string
	ch   chan Delta
	lost chan struct{}
	once sync.Once
	hub  *Hub
}

func (s *hubSub) markLost() { s.once.Do(func() { close(s.lost) }) }

func (s *hubSub) isLost() bool {
	select {
	case <-s.lost:
		return true
	default:
		return false
	}
}

// Deltas streams realtime delta messages for the subscribed jam.
func (s *hubSub) Deltas() <-chan Delta { return s.ch }

// Lost is closed when the subscription no longer receives data: the socket
// dropped, the hub closed, or Cancel was called.
func (s *hubSub) Lost() <-chan struct{} { return s.lost }

// Cancel removes the subscription.
func (s *hubSub) Cancel() { s.hub.unsubscribe(s) }

// Hub multiplexes one authenticated realtime WebSocket per account across many
// jam scopes and subscriptions. It dials lazily, reuses the socket across
// turns, and reports socket loss to every active subscriber.
type Hub struct {
	url   string
	token func(context.Context) (string, error)

	dialMu sync.Mutex

	mu         sync.Mutex
	conn       *Conn
	subs       map[string]map[int]*hubSub
	subscribed map[string]bool
	pending    map[string]map[int]chan error
	nextID     int
	slowDrops  uint64
	onSlowDrop func()
	closed     bool
	closedCh   chan struct{}
}

// SetOnSlowDrop installs a callback invoked whenever a slow subscriber is
// dropped. The server uses it to keep a process-wide monotonic counter that
// survives hub recreation.
func (h *Hub) SetOnSlowDrop(fn func()) {
	h.mu.Lock()
	h.onSlowDrop = fn
	h.mu.Unlock()
}

// NewHub builds a persistent realtime hub. token supplies a fresh Clerk
// session JWT whenever the transport needs to dial or redial.
func NewHub(url string, token func(context.Context) (string, error)) *Hub {
	return &Hub{
		url:        url,
		token:      token,
		subs:       map[string]map[int]*hubSub{},
		subscribed: map[string]bool{},
		pending:    map[string]map[int]chan error{},
		closedCh:   make(chan struct{}),
	}
}

// Subscribe ensures jamID is subscribed on the shared socket and returns a
// stream for its deltas. The subscribe ack is awaited so callers can safely
// post a message right after Subscribe returns without losing early deltas.
func (h *Hub) Subscribe(ctx context.Context, jamID string) (*hubSub, error) {
	if jamID == "" {
		return nil, errors.New("realtime: empty jam id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c, err := h.ensureConn(ctx)
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil, ErrHubClosed
		}
		if h.conn != c {
			// The connection was replaced or lost while ensureConn was returning;
			// retry against the current connection rather than registering a
			// subscription on a dead socket.
			h.mu.Unlock()
			lastErr = errors.New("realtime: connection changed")
			continue
		}
		h.nextID++
		sub := &hubSub{
			id:   h.nextID,
			jam:  jamID,
			ch:   make(chan Delta, 256),
			lost: make(chan struct{}),
			hub:  h,
		}
		if h.subs[jamID] == nil {
			h.subs[jamID] = map[int]*hubSub{}
		}
		h.subs[jamID][sub.id] = sub
		if h.subscribed[jamID] {
			lost := sub.isLost()
			h.mu.Unlock()
			if lost {
				lastErr = errors.New("realtime: subscription lost")
				continue
			}
			return sub, nil
		}
		waiterID := h.nextID + 1
		h.nextID++
		ack := make(chan error, 1)
		if h.pending[jamID] == nil {
			h.pending[jamID] = map[int]chan error{}
		}
		h.pending[jamID][waiterID] = ack
		h.mu.Unlock()

		if err := c.write(ctx, map[string]any{
			"type":   "subscribe",
			"scopes": []string{"jam:" + jamID},
		}); err != nil {
			h.failWaiter(jamID, waiterID, err)
			h.unsubscribe(sub)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// The socket failed before the subscribe frame was written; clear it
			// so the next attempt dials a fresh connection.
			h.connLost(c)
			lastErr = err
			continue
		}

		// A freshly allocated jam may not yet exist when the first subscription arrives.
		retry := time.AfterFunc(1300*time.Millisecond, func() {
			if ctx.Err() == nil {
				_ = c.write(ctx, map[string]any{"type": "subscribe", "scopes": []string{"jam:" + jamID}})
			}
		})
		select {
		case aerr := <-ack:
			retry.Stop()
			if aerr != nil {
				h.unsubscribe(sub)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				lastErr = aerr
				continue
			}
			h.mu.Lock()
			lost := sub.isLost()
			h.mu.Unlock()
			if lost {
				lastErr = errors.New("realtime: subscription lost after subscribe")
				continue
			}
			return sub, nil
		case <-ctx.Done():
			retry.Stop()
			h.failWaiter(jamID, waiterID, ctx.Err())
			h.unsubscribe(sub)
			return nil, ctx.Err()
		case <-h.closedCh:
			retry.Stop()
			h.failWaiter(jamID, waiterID, ErrHubClosed)
			h.unsubscribe(sub)
			return nil, ErrHubClosed
		}
	}
	if lastErr == nil {
		lastErr = errors.New("realtime: subscribe failed")
	}
	return nil, lastErr
}

func (h *Hub) failWaiter(jamID string, id int, err error) {
	h.mu.Lock()
	var ack chan error
	if waiters := h.pending[jamID]; waiters != nil {
		ack = waiters[id]
		delete(waiters, id)
		if len(waiters) == 0 {
			delete(h.pending, jamID)
		}
	}
	h.mu.Unlock()
	if ack != nil {
		select {
		case ack <- err:
		default:
		}
	}
}

func (h *Hub) unsubscribe(sub *hubSub) {
	h.mu.Lock()
	if m := h.subs[sub.jam]; m != nil {
		delete(m, sub.id)
		if len(m) == 0 {
			delete(h.subs, sub.jam)
		}
	}
	sub.markLost()
	h.mu.Unlock()
}

func (h *Hub) ensureConn(ctx context.Context) (*Conn, error) {
	h.dialMu.Lock()
	defer h.dialMu.Unlock()

	h.mu.Lock()
	c := h.conn
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return nil, ErrHubClosed
	}
	if c != nil {
		return c, nil
	}
	jwt, err := h.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("realtime token: %w", err)
	}
	c, err = Dial(ctx, h.url, jwt)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		c.Close()
		return nil, ErrHubClosed
	}
	h.conn = c
	h.subscribed = map[string]bool{}
	h.mu.Unlock()
	go h.readLoop(c)
	return c, nil
}

func (h *Hub) readLoop(c *Conn) {
	for {
		typ, data, err := c.conn.Read(context.Background())
		if err != nil {
			h.connLost(c)
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg serverMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "subscribed":
			h.handleSubscribed(msg.Scopes)
		case "delta":
			if msg.JamID == "" || len(msg.Delta) == 0 {
				continue
			}
			var d Delta
			if err := json.Unmarshal(msg.Delta, &d); err != nil {
				continue
			}
			d.JamID = msg.JamID
			h.handleSubscribed([]string{"jam:" + msg.JamID})
			h.dispatch(d)
		}
	}
}

func (h *Hub) handleSubscribed(scopes []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, scope := range scopes {
		const prefix = "jam:"
		if len(scope) <= len(prefix) || scope[:len(prefix)] != prefix {
			continue
		}
		jamID := scope[len(prefix):]
		h.subscribed[jamID] = true
		for id, ack := range h.pending[jamID] {
			select {
			case ack <- nil:
			default:
			}
			delete(h.pending[jamID], id)
		}
		delete(h.pending, jamID)
	}
}

// dropSlowSubscriber detaches a subscriber whose queue stayed full. Called
// only from the single readLoop goroutine, so no concurrent dispatch can
// enqueue after detachment.
func (h *Hub) dropSlowSubscriber(sub *hubSub) {
	h.mu.Lock()
	removed := false
	if m := h.subs[sub.jam]; m != nil {
		if _, ok := m[sub.id]; ok {
			delete(m, sub.id)
			removed = true
			if len(m) == 0 {
				delete(h.subs, sub.jam)
			}
		}
	}
	var cb func()
	if removed {
		h.slowDrops++
		sub.markLost()
		cb = h.onSlowDrop
	}
	h.mu.Unlock()
	if removed {
		log.Printf("realtime: dropping slow subscriber jam=%s id=%d", sub.jam, sub.id)
		if cb != nil {
			cb()
		}
	}
}

// dispatch delivers d to every subscriber without blocking the hub read loop.
// A subscriber whose queue is full is dropped and marked lost; callers can
// resubscribe/reconnect rather than stalling every other session on the socket.
func (h *Hub) dispatch(d Delta) {
	h.mu.Lock()
	var targets []*hubSub
	for _, sub := range h.subs[d.JamID] {
		targets = append(targets, sub)
	}
	h.mu.Unlock()
	var slow []*hubSub
	for _, sub := range targets {
		select {
		case sub.ch <- d:
		case <-sub.lost:
		case <-h.closedCh:
			return
		default:
			slow = append(slow, sub)
		}
	}
	for _, sub := range slow {
		h.dropSlowSubscriber(sub)
	}
}

func (h *Hub) connLost(c *Conn) {
	h.mu.Lock()
	if h.conn != c {
		h.mu.Unlock()
		return
	}
	h.conn = nil
	h.subscribed = map[string]bool{}
	pending := h.pending
	h.pending = map[string]map[int]chan error{}
	for _, m := range h.subs {
		for _, sub := range m {
			sub.markLost()
		}
	}
	h.subs = map[string]map[int]*hubSub{}
	h.mu.Unlock()

	lostErr := errors.New("realtime: connection lost")
	for _, waiters := range pending {
		for _, ack := range waiters {
			select {
			case ack <- lostErr:
			default:
			}
		}
	}
	c.Close()
}

// HubStats is a point-in-time snapshot for status reporting.
type HubStats struct {
	Connected     bool   `json:"connected"`
	Subscriptions int    `json:"subscriptions"`
	SlowDrops     uint64 `json:"slow_drops"`
}

// Stats reports whether the hub currently holds a socket and how many jam
// subscriptions are attached to it.
func (h *Hub) Stats() HubStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.subs {
		n += len(m)
	}
	return HubStats{Connected: h.conn != nil, Subscriptions: n, SlowDrops: h.slowDrops}
}

// Close shuts the hub and its socket, failing all active subscriptions.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.closedCh)
	c := h.conn
	h.conn = nil
	h.subscribed = map[string]bool{}
	pending := h.pending
	h.pending = map[string]map[int]chan error{}
	for _, m := range h.subs {
		for _, sub := range m {
			sub.markLost()
		}
	}
	h.subs = map[string]map[int]*hubSub{}
	h.mu.Unlock()
	if c != nil {
		c.Close()
	}
	for _, waiters := range pending {
		for _, ack := range waiters {
			select {
			case ack <- ErrHubClosed:
			default:
			}
		}
	}
}
