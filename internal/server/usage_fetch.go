package server

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"capy2api/internal/upstream"
)

const (
	// usageFetchAttempts covers the common commit race where the public SSE
	// transcript arrives a moment before the assistant event with usage is
	// listable through the app API. Each attempt costs one small events query.
	usageFetchAttempts = 2
	// A handful of tail events is enough: the terminal assistant event is
	// followed at most by a message-delivered tool result / notification.
	usageFetchEventLimit = 20
	// usageFetchRetryDelay is a bounded pause between attempts so a commit
	// race has time to settle without extending the total usage_fetch_timeout
	// budget beyond 4s.
	usageFetchRetryDelay = 200 * time.Millisecond
)

// streamingUsageWaitFor returns the synchronous usage backfill wait for model.
// Zero disables the pre-terminal wait; the async cache collector still fills
// usage for metrics after the stream completes.
func (s *Server) streamingUsageWaitFor(model string) time.Duration {
	if s == nil || s.cfg == nil {
		return 0
	}
	bestPrefix := -1
	var override time.Duration
	for prefix, d := range s.cfg.Upstream.StreamingUsageWaitByModel {
		if strings.HasPrefix(model, prefix) && len(prefix) > bestPrefix {
			bestPrefix = len(prefix)
			override = d.Std()
			if override < 0 {
				override = 0
			}
		}
	}
	if bestPrefix >= 0 {
		return override
	}
	wait := s.cfg.Upstream.StreamingUsageWait.Std()
	if wait < 0 {
		return 0
	}
	return wait
}

// fetchTurnUsage reads the committed assistant event from the app API when
// the public SSE stream did not carry token usage. It is bounded by
// upstream.usage_fetch_timeout so a slow app API cannot hold the response.
func (s *Server) fetchTurnUsage(ctx context.Context, jwt, org, jamID, beforeCursor string, turnStart time.Time) *upstream.Usage {
	return s.fetchTurnUsageByEvent(ctx, jwt, org, jamID, beforeCursor, "", turnStart)
}

// fetchTurnUsageByEvent is fetchTurnUsage with an authoritative assistant
// event id (from realtime turn-end). When set, that exact event is preferred
// over the newest-cursor heuristic.
func (s *Server) fetchTurnUsageByEvent(ctx context.Context, jwt, org, jamID, beforeCursor, eventID string, turnStart time.Time) *upstream.Usage {
	if s == nil || s.cfg == nil || s.client == nil || jamID == "" {
		return nil
	}
	timeout := s.cfg.Upstream.UsageFetchTimeout.Std()
	if timeout <= 0 {
		return nil
	}
	fctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastErr error
	for attempt := 1; attempt <= usageFetchAttempts; attempt++ {
		events, err := s.client.ListEvents(fctx, jwt, org, jamID, usageFetchEventLimit)
		if err == nil {
			if u := findAssistantUsageByEvent(events, beforeCursor, eventID, turnStart); u != nil {
				return u
			}
		} else {
			lastErr = err
			if fctx.Err() != nil {
				break
			}
		}
		if attempt == usageFetchAttempts {
			break
		}
		timer := time.NewTimer(usageFetchRetryDelay)
		select {
		case <-fctx.Done():
			timer.Stop()
			lastErr = fctx.Err()
			attempt = usageFetchAttempts // exit loop
		case <-timer.C:
		}
	}
	reqID := ""
	if tr := traceFrom(ctx); tr != nil {
		reqID = tr.getRequestID()
	}
	if lastErr != nil {
		log.Printf("chat: usage fetch jam=%s req=%s: %v", jamID, reqID, lastErr)
	}
	return nil
}

// fetchTurnUsageBounded is the streaming terminal-frame variant: the caller
// accepts at most wait before sending the terminal frame. If the lookup misses
// that budget, the async cache collector still records usage later.
func (s *Server) fetchTurnUsageBounded(ctx context.Context, wait time.Duration, jwt, org, jamID, beforeCursor string, turnStart time.Time) *upstream.Usage {
	if s == nil || ctx == nil || ctx.Err() != nil || wait <= 0 {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return s.fetchTurnUsageByEvent(wctx, jwt, org, jamID, beforeCursor, "", turnStart)
}

// fetchTurnUsageBoundedForEvent is fetchTurnUsageBounded with an authoritative
// assistant event id supplied by the realtime turn-end.
func (s *Server) fetchTurnUsageBoundedForEvent(ctx context.Context, wait time.Duration, jwt, org, jamID, beforeCursor, eventID string, turnStart time.Time) *upstream.Usage {
	if s == nil || ctx == nil || ctx.Err() != nil || wait <= 0 {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return s.fetchTurnUsageByEvent(wctx, jwt, org, jamID, beforeCursor, eventID, turnStart)
}

// findAssistantUsage returns the latest committed assistant usage after the
// turn's starting cursor. The app API's event list is chronological, so the
// newest matching event is scanned first.
func findAssistantUsage(events []upstream.Event, beforeCursor string, turnStart time.Time) *upstream.Usage {
	return findAssistantUsageByEvent(events, beforeCursor, "", turnStart)
}

// findAssistantUsageByEvent prefers the exact assistant event named by the
// realtime turn-end; it falls back to the cursor/timestamp scan when the event
// is absent or carries no usage yet.
func findAssistantUsageByEvent(events []upstream.Event, beforeCursor, eventID string, turnStart time.Time) *upstream.Usage {
	if eventID != "" {
		for i := len(events) - 1; i >= 0; i-- {
			ev := events[i]
			if ev.ID != eventID || ev.Kind != "assistant" {
				continue
			}
			var p upstream.AssistantPayload
			if json.Unmarshal(ev.Payload, &p) == nil && p.Usage != nil && p.Usage.InputTokens > 0 {
				u := *p.Usage
				return &u
			}
		}
		// With an authoritative event id we never guess another assistant event:
		// a turn can contain earlier assistant messages (refused prose, plans),
		// and billing the wrong one is worse than a miss the async collector
		// fills later.
		return nil
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Kind != "assistant" {
			continue
		}
		if beforeCursor != "" && ev.ID <= beforeCursor {
			continue
		}
		var p upstream.AssistantPayload
		if json.Unmarshal(ev.Payload, &p) != nil || p.Usage == nil || p.Usage.InputTokens <= 0 {
			continue
		}
		if !turnStart.IsZero() {
			if t, ok := parsePayloadTime(p.CreatedAt); ok && t.Before(turnStart.Add(-2*time.Second)) {
				continue
			}
		}
		u := *p.Usage
		return &u
	}
	return nil
}
