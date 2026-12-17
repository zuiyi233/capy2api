package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"capy2api/internal/realtime"
	"capy2api/internal/store"
)

// earlyStream serializes two delta streams carrying the same answer: Capy's
// realtime WebSocket (message_user tool-argument deltas) and the public SSE
// stream (assistant frames normalized to deltas). Chunks can arrive in any
// order and with different boundaries.
//
// Each source advances a byte offset through the shared delivered prefix.
// Only unseen suffixes are emitted. This lets one source lead,
// the other catch up, and overlapping chunks collapse without duplicates or
// gaps.
type earlyStream struct {
	terminalOnly    bool
	reqID           string
	onDivergence    func(source string)
	divergences     int
	progress        atomic.Uint64
	watch           atomic.Pointer[stallGuard]
	mu              sync.Mutex
	emit            func(string) error
	reasoning       func(string) error
	rtBytes         int
	pubBytes        int
	pubReconnects   int
	clientText      strings.Builder
	contentChunks   int
	contentBytes    int
	reasoningChunks int
	reasoningBytes  int
	firstContent    time.Time
	lastContent     time.Time
	maxContentGap   time.Duration
	finalReady      chan struct{}
	rtStop          bool
	pubStop         bool
	closed          bool
	err             error
}

// earlyStreamStats is a point-in-time snapshot of what reached the client.
type earlyStreamStats struct {
	ContentChunks   int
	ContentBytes    int
	ReasoningChunks int
	ReasoningBytes  int
	PubBytes        int
	RtBytes         int
	PubReconnects   int
	FirstContent    time.Time
	LastContent     time.Time
	MaxContentGap   time.Duration
	OneBlock        bool
	Divergences     int
}

func newEarlyStream(emit func(string) error, reasoning func(string) error) *earlyStream {
	return &earlyStream{emit: emit, reasoning: reasoning, finalReady: make(chan struct{}, 1)}
}

func (e *earlyStream) writeLocked(text string) {
	if text == "" || e.err != nil {
		return
	}
	if err := e.emit(text); err != nil {
		e.err = err
		return
	}
	now := time.Now()
	if e.contentChunks > 0 {
		if gap := now.Sub(e.lastContent); gap > e.maxContentGap {
			e.maxContentGap = gap
		}
	}
	e.contentChunks++
	e.contentBytes += len(text)
	if e.firstContent.IsZero() {
		e.firstContent = now
	}
	e.lastContent = now
	e.clientText.WriteString(text)
}

func (e *earlyStream) appendLocked(source, chunk string) {
	if chunk == "" || e.closed || e.err != nil {
		return
	}
	// Each source already matched through its last offset. Compare only the
	// overlapping bytes in this chunk; never rebuild or rescan the full reply.
	offset, stopped := &e.pubBytes, &e.pubStop
	if source == "rt" {
		offset, stopped = &e.rtBytes, &e.rtStop
	}
	if *stopped {
		return
	}
	delivered := e.clientText.String()
	avail := len(delivered) - *offset
	if avail < 0 {
		*stopped = true
		e.noteDivergenceLocked(source, fmt.Sprintf("offset %d beyond delivered %d", *offset, len(delivered)))
		return
	}
	n := min(len(chunk), avail)
	if chunk[:n] != delivered[*offset:*offset+n] {
		*stopped = true
		e.noteDivergenceLocked(source, fmt.Sprintf("diverged at offset %d", *offset))
		return
	}
	*offset += len(chunk)
	e.writeLocked(chunk[n:])
}

func (e *earlyStream) emitRealtime(chunk string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.appendLocked("rt", chunk)
}

// noteDivergenceLocked records that one source disagreed with bytes already
// sent to the client. The client-visible prefix cannot be rolled back, so the
// disagreeing source is stopped and the event is counted/traced for diagnosis.
func (e *earlyStream) noteDivergenceLocked(source, detail string) {
	e.divergences++
	log.Printf("chat: %s stream %s (req=%s)", source, detail, e.reqID)
	if e.onDivergence != nil {
		e.onDivergence(source)
	}
}

// emitReasoning forwards thinking tokens from the realtime stream. Only the
// realtime socket exposes them; the public SSE API does not.
func (e *earlyStream) emitReasoning(text string) {
	if text == "" || e.reasoning == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.err != nil || e.clientText.Len() != 0 {
		return
	}
	if err := e.reasoning(text); err != nil {
		e.err = err
		return
	}
	e.reasoningChunks++
	e.reasoningBytes += len(text)
}

// emitAuthoritative feeds text from the public SSE/polling path.
func (e *earlyStream) emitAuthoritative(text string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.appendLocked("pub", text)
	return e.err
}

func (e *earlyStream) finish() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
}

func (e *earlyStream) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// realtimeTerminalOnly reports whether preliminary realtime text-delta prose
// must be suppressed for model. Prefix matching lets configuration use "deepseek/".
func (s *Server) realtimeTerminalOnly(model string) bool {
	for _, prefix := range s.cfg.Realtime.TerminalOnlyModels {
		if p := strings.TrimSpace(prefix); p != "" && strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

// RealtimeBytes reports how much text the realtime socket contributed.
func (e *earlyStream) RealtimeBytes() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rtBytes
}

// notePublicReconnect records a public-SSE reconnect attempt for diagnostics.
func (e *earlyStream) notePublicReconnect() {
	e.mu.Lock()
	e.pubReconnects++
	e.mu.Unlock()
}

// stats returns a lock-guarded snapshot of delivered streaming metrics.
func (e *earlyStream) stats() earlyStreamStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return earlyStreamStats{
		ContentChunks:   e.contentChunks,
		ContentBytes:    e.contentBytes,
		ReasoningChunks: e.reasoningChunks,
		ReasoningBytes:  e.reasoningBytes,
		PubBytes:        e.pubBytes,
		RtBytes:         e.rtBytes,
		PubReconnects:   e.pubReconnects,
		FirstContent:    e.firstContent,
		LastContent:     e.lastContent,
		MaxContentGap:   e.maxContentGap,
		OneBlock:        e.contentBytes > 0 && e.contentChunks == 1,
		Divergences:     e.divergences,
	}
}

// feedRealtimeDelta forwards one realtime delta into the early stream and
// records first-output timing. Shared by the persistent hub and the legacy
// per-request socket path.
func feedRealtimeDelta(ctx context.Context, early *earlyStream, tracker *realtime.FinalTextTracker, d realtime.Delta) error {
	// DeepSeek's preliminary prose can be unrelated to its message_user
	// answer. Only stream terminal calls; stored prose remains a fallback.
	if early.terminalOnly && d.Type == "llm-event" && d.Event.Type == "text-delta" {
		return nil
	}
	reasoning := d.Type == "llm-event" && d.Event.Type == "reasoning-delta" && d.Event.Text != ""
	chunk := tracker.Apply(d)
	// Wake the authoritative poll on a terminal message, without accepting a
	// tentative tool argument or skipping validation of the stored event.
	if d.Type == "llm-event" && d.Event.Type == "tool-call" && d.Event.Name == "message_user" {
		var v struct {
			State string `json:"state"`
		}
		if json.Unmarshal(d.Event.Input, &v) == nil && (v.State == "final" || v.State == "needs_you") {
			select {
			case early.finalReady <- struct{}{}:
			default:
			}
		}
	}
	if reasoning || chunk != "" {
		early.progress.Add(1)
		early.watch.Load().Touch()
		if tr := traceFrom(ctx); tr != nil {
			tr.markFirstFrame()
		}
	}
	if reasoning {
		early.emitReasoning(d.Event.Text)
		if e := early.Err(); e != nil {
			return e
		}
	}
	if chunk != "" {
		early.emitRealtime(chunk)
		if e := early.Err(); e != nil {
			return e
		}
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return ctx.Err() == nil
	}
}

// runRealtimeEarly attaches to Capy's realtime gateway in the background and
// forwards message_user answer deltas. With persistent mode it reuses the
// account's shared WebSocket hub; otherwise it dials one socket per request.
func (s *Server) runRealtimeEarly(ctx context.Context, acc *store.Account, jwt string, jamCh <-chan string, early *earlyStream, ready chan<- bool) {
	notified := false
	notify := func(ok bool) {
		if ready == nil || notified {
			return
		}
		notified = true
		select {
		case ready <- ok:
		default:
		}
	}
	defer func() { notify(false) }()

	if s.realtimePersistent() && acc != nil {
		hub := s.realtimeHub(acc)
		if hub == nil {
			return
		}
		var jamID string
		select {
		case jamID = <-jamCh:
		case <-ctx.Done():
			return
		}
		const maxRealtimeResubscribes = 2
		for attempt := 0; attempt <= maxRealtimeResubscribes; attempt++ {
			if ctx.Err() != nil {
				return
			}
			subCtx, cancel := context.WithTimeout(ctx, 9*time.Second)
			sub, err := hub.Subscribe(subCtx, jamID)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("chat: realtime hub subscribe jam=%s req=%s attempt=%d: %v", jamID, reqIDFromCtx(ctx), attempt+1, err)
				if attempt < maxRealtimeResubscribes {
					if !sleepContext(ctx, time.Duration(attempt+1)*150*time.Millisecond) {
						return
					}
					s.realtimeResubscribes.Add(1)
					continue
				}
				return
			}
			notify(true)
			tracker := realtime.NewFinalTextTracker()
			lost := false
			for !lost {
				select {
				case d := <-sub.Deltas():
					if err := feedRealtimeDelta(ctx, early, tracker, d); err != nil {
						sub.Cancel()
						return
					}
				case <-sub.Lost():
					if ctx.Err() == nil {
						log.Printf("chat: realtime hub subscription lost jam=%s req=%s attempt=%d", jamID, reqIDFromCtx(ctx), attempt+1)
					}
					lost = true
				case <-ctx.Done():
					sub.Cancel()
					return
				}
			}
			sub.Cancel()
			if ctx.Err() != nil || attempt == maxRealtimeResubscribes {
				return
			}
			s.realtimeResubscribes.Add(1)
			if !sleepContext(ctx, time.Duration(attempt+1)*150*time.Millisecond) {
				return
			}
		}
		return
	}

	conn, err := realtime.Dial(ctx, s.cfg.Realtime.URL, jwt)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("chat: realtime unavailable (%v); req=%s using public SSE only", err, reqIDFromCtx(ctx))
		}
		return
	}
	defer conn.Close()

	var jamID string
	select {
	case jamID = <-jamCh:
	case <-ctx.Done():
		return
	}
	subCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	err = conn.SubscribeJamAndWait(subCtx, jamID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("chat: realtime subscribe jam=%s req=%s: %v", jamID, reqIDFromCtx(ctx), err)
		}
		return
	}
	notify(true)
	tracker := realtime.NewFinalTextTracker()
	err = conn.Watch(ctx, jamID, func(d realtime.Delta) error {
		return feedRealtimeDelta(ctx, early, tracker, d)
	})
	if err != nil && ctx.Err() == nil {
		log.Printf("chat: realtime watch jam=%s req=%s: %v", jamID, reqIDFromCtx(ctx), err)
	}
}
