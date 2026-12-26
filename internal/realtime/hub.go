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

// ErrHubSubscriptionLimit is returned when the local subscription table is full.
var ErrHubSubscriptionLimit = errors.New("realtime: subscription limit reached")

const (
	defaultHubUnsubscribeDelay = 5 * time.Minute
	maxHubSubsPerJam           = 32
	maxHubSubsTotal            = 1024
	hubWriteTimeout            = 5 * time.Second
	subscribeRetryDelay        = 1300 * time.Millisecond
	keepaliveDialTimeout       = 10 * time.Second
	keepalivePingTimeout       = 5 * time.Second
)

type hubTimer struct {
	timer *time.Timer
	gen   uint64
}

// HubCallbacks reports subscription lifecycle events to the server so it can
// keep process-wide monotonic counters that survive hub recreation.
type HubCallbacks struct {
	OnSubscribeRetry   func()
	OnSubscribeTimeout func()
	OnUnsubscribe      func(error)
	OnLimitReject      func()
}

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

	unsubscribeDelay time.Duration
	unsubTimers      map[string]*hubTimer
	nextTimerGen     uint64
	subLimitPerJam   int
	subLimitTotal    int
	subRetries       uint64
	subTimeouts      uint64
	unsubscribes     uint64
	unsubErrors      uint64
	limitRejects     uint64
	onSubscribeRetry func()
	onSubTimeout     func()
	onUnsubscribe    func(error)
	onLimitReject    func()

	closed           bool
	closedCh         chan struct{}
	keepaliveStarted bool
}

// SetOnSlowDrop installs a callback invoked whenever a slow subscriber is
// dropped. The server uses it to keep a process-wide monotonic counter that
// survives hub recreation.
func (h *Hub) SetOnSlowDrop(fn func()) {
	h.mu.Lock()
	h.onSlowDrop = fn
	h.mu.Unlock()
}

// SetCallbacks installs lifecycle callbacks for metrics accounting.
func (h *Hub) SetCallbacks(cb HubCallbacks) {
	h.mu.Lock()
	h.onSubscribeRetry = cb.OnSubscribeRetry
	h.onSubTimeout = cb.OnSubscribeTimeout
	h.onUnsubscribe = cb.OnUnsubscribe
	h.onLimitReject = cb.OnLimitReject
	h.mu.Unlock()
}

// SetUnsubscribeDelay overrides the grace period before an unused upstream
// subscription is released. Primarily useful in tests.
func (h *Hub) SetUnsubscribeDelay(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.mu.Lock()
	h.unsubscribeDelay = d
	h.mu.Unlock()
}

// StartKeepalive keeps the account's shared socket warm: when no socket is
// open it dials one in the background, and when one is open it pings it so a
// half-open connection is detected before a turn relies on it. A zero or
// negative interval disables keepalive.
func (h *Hub) StartKeepalive(interval time.Duration) {
	if interval <= 0 {
		return
	}
	h.mu.Lock()
	if h.closed || h.keepaliveStarted {
		h.mu.Unlock()
		return
	}
	h.keepaliveStarted = true
	h.mu.Unlock()
	go h.keepaliveLoop(interval)
}

func (h *Hub) keepaliveLoop(interval time.Duration) {
	// Dial or verify right away so a hub created at startup is warm before its
	// first turn rather than waiting one full interval.
	h.keepaliveOnce()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-h.closedCh:
			return
		case <-t.C:
			h.keepaliveOnce()
		}
	}
}

func (h *Hub) keepaliveOnce() {
	h.mu.Lock()
	c := h.conn
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return
	}
	if c == nil {
		ctx, cancel := context.WithTimeout(context.Background(), keepaliveDialTimeout)
		defer cancel()
		if _, err := h.ensureConn(ctx); err != nil {
			if !errors.Is(err, ErrHubClosed) {
				log.Printf("realtime: keepalive dial failed: %v", err)
			}
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), keepalivePingTimeout)
	defer cancel()
	if err := c.conn.Ping(ctx); err != nil {
		log.Printf("realtime: keepalive ping failed, dropping socket: %v", err)
		h.connLost(c)
	}
}

func (h *Hub) noteSubscribeRetry(jamID, reason string) {
	h.mu.Lock()
	h.subRetries++
	cb := h.onSubscribeRetry
	h.mu.Unlock()
	log.Printf("realtime: subscribe retry jam=%s reason=%s", jamID, reason)
	if cb != nil {
		cb()
	}
}

func (h *Hub) noteSubscribeTimeout(jamID string, err error) {
	h.mu.Lock()
	h.subTimeouts++
	cb := h.onSubTimeout
	h.mu.Unlock()
	log.Printf("realtime: subscribe wait ended before ack jam=%s: %v", jamID, err)
	if cb != nil {
		cb()
	}
}

func (h *Hub) noteUnsubscribe(jamID string, err error) {
	h.mu.Lock()
	h.unsubscribes++
	if err != nil {
		h.unsubErrors++
	}
	cb := h.onUnsubscribe
	h.mu.Unlock()
	if err != nil {
		log.Printf("realtime: upstream unsubscribe failed jam=%s: %v", jamID, err)
	} else {
		log.Printf("realtime: upstream unsubscribe sent jam=%s", jamID)
	}
	if cb != nil {
		cb(err)
	}
}

func (h *Hub) totalSubsLocked() int {
	n := 0
	for _, m := range h.subs {
		n += len(m)
	}
	return n
}

func (h *Hub) stopUnsubTimerLocked(jamID string) {
	if t := h.unsubTimers[jamID]; t != nil {
		t.timer.Stop()
		delete(h.unsubTimers, jamID)
	}
}

func (h *Hub) scheduleUnsubscribeLocked(jamID string, c *Conn) {
	if h.closed || c == nil || h.conn != c || !h.subscribed[jamID] || len(h.subs[jamID]) > 0 {
		return
	}
	if _, exists := h.unsubTimers[jamID]; exists {
		return
	}
	h.nextTimerGen++
	gen := h.nextTimerGen
	h.unsubTimers[jamID] = &hubTimer{
		timer: time.AfterFunc(h.unsubscribeDelay, func() { h.expireUnsubscribe(jamID, c, gen) }),
		gen:   gen,
	}
}

func (h *Hub) expireUnsubscribe(jamID string, c *Conn, gen uint64) {
	h.mu.Lock()
	entry := h.unsubTimers[jamID]
	if entry == nil || entry.gen != gen {
		h.mu.Unlock()
		return
	}
	delete(h.unsubTimers, jamID)
	if h.closed || h.conn != c || !h.subscribed[jamID] || len(h.subs[jamID]) > 0 {
		h.mu.Unlock()
		return
	}
	delete(h.subscribed, jamID)
	// Write while holding h.mu so a concurrent Subscribe cannot send a new
	// subscribe frame before this unsubscribe lands and then get unsubscribed.
	ctx, cancel := context.WithTimeout(context.Background(), hubWriteTimeout)
	err := c.write(ctx, map[string]any{
		"type":   "unsubscribe",
		"scopes": []string{"jam:" + jamID},
	})
	cancel()
	h.unsubscribes++
	if err != nil {
		h.unsubErrors++
	}
	cb := h.onUnsubscribe
	h.mu.Unlock()
	if err != nil {
		log.Printf("realtime: upstream unsubscribe failed jam=%s: %v", jamID, err)
	} else {
		log.Printf("realtime: upstream unsubscribe sent jam=%s", jamID)
	}
	if cb != nil {
		cb(err)
	}
}

// NewHub builds a persistent realtime hub. token supplies a fresh Clerk
// session JWT whenever the transport needs to dial or redial.
func NewHub(url string, token func(context.Context) (string, error)) *Hub {
	return &Hub{
		url:              url,
		token:            token,
		subs:             map[string]map[int]*hubSub{},
		subscribed:       map[string]bool{},
		pending:          map[string]map[int]chan error{},
		unsubTimers:      map[string]*hubTimer{},
		unsubscribeDelay: defaultHubUnsubscribeDelay,
		subLimitPerJam:   maxHubSubsPerJam,
		subLimitTotal:    maxHubSubsTotal,
		closedCh:         make(chan struct{}),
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
		if attempt > 0 {
			h.noteSubscribeRetry(jamID, "previous attempt failed")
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
		if m := h.subs[jamID]; len(m) > 0 {
			for id, existing := range m {
				if existing.isLost() {
					delete(m, id)
				}
			}
			if len(m) == 0 {
				delete(h.subs, jamID)
			}
		}
		if len(h.subs[jamID]) >= h.subLimitPerJam || h.totalSubsLocked() >= h.subLimitTotal {
			h.limitRejects++
			limitCB := h.onLimitReject
			perJamLimit, totalLimit := h.subLimitPerJam, h.subLimitTotal
			h.mu.Unlock()
			log.Printf("realtime: subscription limit reached jam=%s per_jam=%d total=%d", jamID, perJamLimit, totalLimit)
			if limitCB != nil {
				limitCB()
			}
			return nil, ErrHubSubscriptionLimit
		}
		h.stopUnsubTimerLocked(jamID)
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
		retry := time.AfterFunc(subscribeRetryDelay, func() {
			if ctx.Err() != nil {
				return
			}
			h.mu.Lock()
			already := h.subscribed[jamID] || h.conn != c || h.closed
			h.mu.Unlock()
			if already {
				return
			}
			h.noteSubscribeRetry(jamID, "subscribe ack not received within retry delay")
			_ = c.write(ctx, map[string]any{"type": "subscribe", "scopes": []string{"jam:" + jamID}})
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
			cerr := ctx.Err()
			h.noteSubscribeTimeout(jamID, cerr)
			h.failWaiter(jamID, waiterID, cerr)
			h.unsubscribe(sub)
			return nil, cerr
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
	removed := false
	if m := h.subs[sub.jam]; m != nil {
		if _, ok := m[sub.id]; ok {
			removed = true
			delete(m, sub.id)
		}
		if len(m) == 0 {
			delete(h.subs, sub.jam)
		}
	}
	sub.markLost()
	if removed && len(h.subs[sub.jam]) == 0 && h.subscribed[sub.jam] && h.conn != nil && !h.closed {
		h.scheduleUnsubscribeLocked(sub.jam, h.conn)
	}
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
	for jamID := range h.unsubTimers {
		h.stopUnsubTimerLocked(jamID)
	}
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
		// A local subscriber may have been cancelled while its subscribe ack was
		// in flight. Schedule delayed upstream cleanup instead of leaking a scope.
		if len(h.subs[jamID]) == 0 {
			h.scheduleUnsubscribeLocked(jamID, h.conn)
		}
	}
	h.mu.Unlock()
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
	if removed && len(h.subs[sub.jam]) == 0 && h.subscribed[sub.jam] && h.conn != nil && !h.closed {
		h.scheduleUnsubscribeLocked(sub.jam, h.conn)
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
	for jamID := range h.unsubTimers {
		h.stopUnsubTimerLocked(jamID)
	}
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
	Connected          bool   `json:"connected"`
	Subscriptions      int    `json:"subscriptions"`
	SlowDrops          uint64 `json:"slow_drops"`
	SubscribeRetries   uint64 `json:"subscribe_retries,omitempty"`
	SubscribeTimeouts  uint64 `json:"subscribe_timeouts,omitempty"`
	Unsubscribes       uint64 `json:"unsubscribes,omitempty"`
	UnsubscribeErrors  uint64 `json:"unsubscribe_errors,omitempty"`
	SubscriptionLimits uint64 `json:"subscription_limit_rejects,omitempty"`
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
	return HubStats{
		Connected:          h.conn != nil,
		Subscriptions:      n,
		SlowDrops:          h.slowDrops,
		SubscribeRetries:   h.subRetries,
		SubscribeTimeouts:  h.subTimeouts,
		Unsubscribes:       h.unsubscribes,
		UnsubscribeErrors:  h.unsubErrors,
		SubscriptionLimits: h.limitRejects,
	}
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
	for jamID := range h.unsubTimers {
		h.stopUnsubTimerLocked(jamID)
	}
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
