package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/upstream"
)

func TestResponseStoreScopeTTLAndCapacity(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	rs := newResponseStore(time.Minute, 2)
	rs.now = func() time.Time { return now }
	rs.Put("key-a", "resp_1", "session-1")
	rs.Put("key-a", "resp_2", "session-2")
	if got, ok := rs.Get("key-a", "resp_1"); !ok || got != "session-1" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
	if _, ok := rs.Get("key-b", "resp_1"); ok {
		t.Fatal("response id leaked across API-key scopes")
	}
	rs.Put("key-a", "resp_3", "session-3")
	if _, ok := rs.Get("key-a", "resp_1"); ok {
		t.Fatal("oldest response was not evicted")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := rs.Get("key-a", "resp_3"); ok {
		t.Fatal("expired response still resolvable")
	}
}

func TestResolveSessionUsesPreviousResponseContinuation(t *testing.T) {
	cfg := config.Defaults()
	s := New(cfg, nil, nil, nil)
	req := &chatRequest{
		Model:           "local",
		Messages:        []chatMessage{msg("user", "follow up")},
		continuationKey: "k:default|sid:auto=bound-session",
		PromptCacheKey:  "different-hint",
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	res := s.resolveSession(r, req)
	if res == nil || res.Selection.Key != req.continuationKey || res.Selection.Source != "previous_response_id" {
		t.Fatalf("unexpected resolution: %+v", res)
	}
}

func TestHandleResponsesRejectsUnknownPreviousResponse(t *testing.T) {
	cfg := config.Defaults()
	s := New(cfg, nil, nil, nil)
	body := `{"model":"local","input":"hi","previous_response_id":"resp_missing"}`
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handleResponses(w, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "previous_response_id") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestFetchTurnUsageFromAppAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/orgs/org_1/jams/jam_1/events") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
			{"id": "ev_001", "kind": "assistant", "payload": map[string]any{
				"usage": map[string]any{"inputTokens": 999, "outputTokens": 9},
			}},
			{"id": "ev_002", "kind": "assistant", "payload": map[string]any{
				"createdAt": "2026-12-17T10:00:05Z",
				"usage": map[string]any{
					"inputTokens": 120, "outputTokens": 30,
					"cacheReadTokens": 80, "reasoningTokens": 10,
				},
			}},
		}})
	}))
	defer srv.Close()
	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := New(cfg, nil, nil, upstream.NewClient(cfg))
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	u := s.fetchTurnUsage(context.Background(), "jwt", "org_1", "jam_1", "ev_001", start)
	if u == nil || u.InputTokens != 120 || u.OutputTokens != 30 || u.CacheReadTokens != 80 || u.ReasoningTokens != 10 {
		t.Fatalf("usage=%+v", u)
	}
}

func TestFetchTurnUsageRetriesWhenUsageEventCommitsLate(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
				{"id": "ev_001", "kind": "assistant", "payload": map[string]any{"text": "half committed"}},
			}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
			{"id": "ev_002", "kind": "assistant", "payload": map[string]any{
				"createdAt": "2026-12-17T10:00:05Z",
				"usage":     map[string]any{"inputTokens": 321, "outputTokens": 45},
			}},
		}})
	}))
	defer srv.Close()
	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := New(cfg, nil, nil, upstream.NewClient(cfg))
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	u := s.fetchTurnUsage(context.Background(), "jwt", "org_1", "jam_1", "ev_000", start)
	if u == nil || u.InputTokens != 321 || u.OutputTokens != 45 {
		t.Fatalf("usage=%+v calls=%d", u, calls)
	}
	if calls != 2 {
		t.Fatalf("calls=%d, want 2", calls)
	}
}

func TestFetchTurnUsageDisabledByZeroTimeout(t *testing.T) {
	cfg := config.Defaults()
	cfg.Upstream.UsageFetchTimeout = 0
	s := New(cfg, nil, nil, nil)
	if u := s.fetchTurnUsage(context.Background(), "jwt", "org", "jam", "", time.Now()); u != nil {
		t.Fatalf("expected nil, got %+v", u)
	}
}

func TestFindAssistantUsageSkipsStaleAndCursoredEvents(t *testing.T) {
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	events := []upstream.Event{
		{ID: "ev_1", Kind: "assistant", Payload: json.RawMessage(`{"createdAt":"2026-12-17T10:00:05Z","usage":{"inputTokens":10,"outputTokens":1}}`)},
		{ID: "ev_2", Kind: "assistant", Payload: json.RawMessage(`{"createdAt":"2026-12-17T09:50:00Z","usage":{"inputTokens":20,"outputTokens":2}}`)},
	}
	if u := findAssistantUsage(events, "ev_1", start); u != nil {
		t.Fatalf("cursored event accepted: %+v", u)
	}
	if u := findAssistantUsage(events, "ev_0", start); u == nil || u.InputTokens != 10 {
		t.Fatalf("current event rejected: %+v", u)
	}
	staleOnly := []upstream.Event{events[1]}
	if u := findAssistantUsage(staleOnly, "ev_0", start); u != nil {
		t.Fatalf("event before turn start accepted: %+v", u)
	}
}

func TestAnthropicPartialFailureHasNoTerminalEvents(t *testing.T) {
	w := httptest.NewRecorder()
	as := newAnthropicSink(newSSEStream(w), "claude-local")
	as.Start("m", 1)
	_ = as.Content("partial")
	as.Error("upstream_error", "failed")
	as.Finish("stop")
	body := w.Body.String()
	if !strings.Contains(body, "event: error") || strings.Contains(body, "message_stop") || strings.Contains(body, "message_delta") {
		t.Fatal(body)
	}
}

func TestAnthropicFinishCarriesUsage(t *testing.T) {
	var usage turnUsage
	usage.add(&upstream.Usage{InputTokens: 35, OutputTokens: 7, CacheReadTokens: 20})
	w := httptest.NewRecorder()
	as := newAnthropicSink(newSSEStream(w), "claude-local")
	as.req = &chatRequest{usage: usage}
	as.Start("m", 1)
	as.Finish("stop")
	body := w.Body.String()
	if !strings.Contains(body, `"input_tokens":15`) || !strings.Contains(body, `"cache_read_input_tokens":20`) || !strings.Contains(body, `"output_tokens":7`) || !strings.Contains(body, "message_stop") {
		t.Fatal(body)
	}
}
