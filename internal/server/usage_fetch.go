package server

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"capy2api/internal/upstream"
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
	events, err := s.client.ListEvents(fctx, jwt, org, jamID, 30)
	if err != nil {
		log.Printf("chat: usage fetch jam=%s: %v", jamID, err)
		return nil
	}
	return findAssistantUsage(events, beforeCursor, turnStart)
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
