package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"capy2api/internal/config"
)

func sessionTestRequest(method, path, ua, originator string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	if originator != "" {
		r.Header.Set("Originator", originator)
	}
	ctx := context.WithValue(r.Context(), keyCtxKey{}, &keyIdentity{name: "friend"})
	return r.WithContext(ctx)
}

func TestExplicitSessionIsolatedByClientAndProtocol(t *testing.T) {
	s := &Server{cfg: &config.Config{}, sess: newSessionStore(30*time.Minute, 100)}
	base := []chatMessage{msg("user", "do the task")}

	codex := sessionTestRequest(http.MethodPost, "/v1/responses", "codex_cli_rs/0.55.0", "codex_cli_rs")
	codex.Header.Set("Session-ID", "fixed-session-id")
	dsh := sessionTestRequest(http.MethodPost, "/v1/responses", "OpenAI/JS 6.0.0", "")
	dsh.Header.Set("Session-ID", "fixed-session-id")

	kCodex := s.resolveSession(codex, &chatRequest{Messages: base}).Selection
	kDSH := s.resolveSession(dsh, &chatRequest{Messages: base}).Selection
	if kCodex.Source != "header:session-id" || kDSH.Source != "header:session-id" {
		t.Fatalf("sources = %q / %q", kCodex.Source, kDSH.Source)
	}
	if kCodex.Key == kDSH.Key {
		t.Fatalf("two clients with the same session header shared key %q", kCodex.Key)
	}
}

func TestAutoSessionIsolatedByClient(t *testing.T) {
	s := &Server{cfg: &config.Config{}, sess: newSessionStore(30*time.Minute, 100)}
	base := []chatMessage{msg("user", "same opening")}

	codex := sessionTestRequest(http.MethodPost, "/v1/responses", "codex_cli_rs/0.55.0", "codex_cli_rs")
	dsh := sessionTestRequest(http.MethodPost, "/v1/responses", "OpenAI/JS 6.0.0", "")
	kCodex := s.resolveSession(codex, &chatRequest{Messages: base}).Selection
	kDSH := s.resolveSession(dsh, &chatRequest{Messages: base}).Selection
	if kCodex.BaseKey == "" || kDSH.BaseKey == "" || kCodex.BaseKey == kDSH.BaseKey {
		t.Fatalf("auto base keys = %q / %q, want distinct non-empty", kCodex.BaseKey, kDSH.BaseKey)
	}
	if kCodex.Key == kDSH.Key {
		t.Fatalf("two clients shared auto session key %q", kCodex.Key)
	}
}

func TestResponseStoreScopesSameID(t *testing.T) {
	st := newResponseStore(time.Hour, 10)
	st.Put("alice", "resp_1", "key-alice")
	st.Put("bob", "resp_1", "key-bob")
	if got, ok := st.Get("alice", "resp_1"); !ok || got != "key-alice" {
		t.Fatalf("alice lookup = %q, %v", got, ok)
	}
	if got, ok := st.Get("bob", "resp_1"); !ok || got != "key-bob" {
		t.Fatalf("bob lookup = %q, %v", got, ok)
	}
	if _, ok := st.Get("carol", "resp_1"); ok {
		t.Fatal("unrelated scope resolved another scope's response id")
	}
}

func TestCursorResyncFlagLifecycle(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	ss.put("k", &chatSession{jamID: "jam-1"})
	ss.markCursorResync("k")
	if got := ss.get("k"); got == nil || !got.needsCursorResync {
		t.Fatalf("session after markCursorResync = %+v", got)
	}
	ss.clearCursorResync("k")
	if got := ss.get("k"); got == nil || got.needsCursorResync {
		t.Fatalf("session after clearCursorResync = %+v", got)
	}
}

func TestNextHistorySigMatchesToolCallContinuation(t *testing.T) {
	calls := []openAIToolCall{{
		ID:   "call_1",
		Type: "function",
		Function: openAIToolFunction{
			Name:      "shell",
			Arguments: `{"cmd":"ls"}`,
		},
	}}

	// The request before the reply carries only the user prompt.
	prev := []chatMessage{msg("system", "SYS"), msg("user", "list files")}
	replyText := "checking"
	histSig := nextHistorySig(prev, replyText, calls)

	// The client sends back its own copy of the assistant turn; argument JSON
	// key order/whitespace may differ. The prefix through the last assistant
	// message must match the stored historySig.
	var tc messageToolCall
	tc.ID = "call_1"
	tc.Type = "function"
	tc.Function.Name = "shell"
	tc.Function.Arguments = `{ "cmd" : "ls" }`
	continuation := []chatMessage{
		msg("system", "SYS"),
		msg("user", "list files"),
		{Role: "assistant", Content: jsonString(replyText), ToolCalls: []messageToolCall{tc}},
		{Role: "tool", ToolCallID: "call_1", Content: jsonString("a.txt")},
		msg("user", "summarize"),
	}
	fp := footprintFor(continuation)
	if !fp.HasAssistant || fp.HistorySig == "" {
		t.Fatalf("continuation footprint = %+v", fp)
	}
	if fp.HistorySig != histSig {
		t.Fatalf("continuation history digest = %q, want %q", fp.HistorySig, histSig)
	}
}
