package server

import (
	"context"
	"encoding/json"
	"log"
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
	usageFetchEventLimit = 10
)

// fetchTurnUsage reads the committed assistant event from the app API when
// the public SSE stream did not carry token usage. It is bounded by
// upstream.usage_fetch_timeout so a slow app API cannot hold the response.
func (s *Server) fetchTurnUsage(ctx context.Context, jwt, org, jamID, beforeCursor string, turnStart time.Time) *upstream.Usage {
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
			if u := findAssistantUsage(events, beforeCursor, turnStart); u != nil {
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
	}
	if lastErr != nil {
		log.Printf("chat: usage fetch jam=%s: %v", jamID, lastErr)
	}
	return nil
}

// findAssistantUsage returns the latest committed assistant usage after the
// turn's starting cursor. The app API's event list is chronological, so the
// newest matching event is scanned first.
func findAssistantUsage(events []upstream.Event, beforeCursor string, turnStart time.Time) *upstream.Usage {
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
