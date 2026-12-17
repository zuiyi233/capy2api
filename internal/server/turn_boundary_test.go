package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/realtime"
	"capy2api/internal/upstream"
)

func TestTerminalOnlyIgnoresDraftText(t *testing.T) {
	var got string
	e := newEarlyStream(func(text string) error { got += text; return nil }, nil)
	e.terminalOnly = true
	tr := realtime.NewFinalTextTracker()
	d := realtime.Delta{Type: "llm-event"}
	d.Event.Type, d.Event.Text = "text-delta", "draft"
	feedRealtimeDelta(context.Background(), e, tr, d)
	d.Event.Type, d.Event.Name, d.Event.ID = "tool-call", "message_user", "1"
	d.Event.Input = json.RawMessage(`{"state":"final","text":"current"}`)
	feedRealtimeDelta(context.Background(), e, tr, d)
	e.emitAuthoritative("current")
	if got != "current" {
		t.Fatalf("draft blocked final: %q", got)
	}
}

func TestQueuedFinalBeforeCurrentMessage(t *testing.T) {
	b := pollBoundary{waiting: true}
	var answer string
	for _, ev := range []upstream.Event{
		{Kind: "assistant", Payload: json.RawMessage(`{"blocks":[{"type":"tool_use","toolName":"message_user","args":{"text":"old suggestion","state":"final"}}]}`)},
		{Kind: "message", Payload: json.RawMessage(`{"actor":{"type":"system"}}`)},
		{Kind: "assistant", Payload: json.RawMessage(`{"blocks":[{"type":"tool_use","toolName":"message_user","args":{"text":"previous","state":"final"}}]}`)},
		{Kind: "message", Payload: json.RawMessage(`{"actor":{"type":"user"}}`)},
		{Kind: "assistant", Payload: json.RawMessage(`{"blocks":[{"type":"tool_use","toolName":"message_user","args":{"text":"current","state":"final"}}]}`)},
	} {
		if b.accept(ev) && ev.Kind == "assistant" && upstream.IsFinalMessage(ev.Payload) {
			answer, _ = upstream.ExtractMessageUserText(ev.Payload)
			break
		}
	}
	if answer != "current" {
		t.Fatalf("returned %q", answer)
	}
}

func TestIdleMustDrainPendingEvents(t *testing.T) {
	var b pollBoundary
	if b.idleDrained(0, false) || b.idleDrained(1, false) || b.idleDrained(0, true) || !b.idleDrained(0, false) {
		t.Fatal("idle did not wait for a quiet event snapshot")
	}
}

func TestResponsesSuggestionDoesNotAdvanceChat(t *testing.T) {
	s := New(config.Defaults(), nil, nil, nil)
	r := httptest.NewRequest("POST", "/v1/responses", nil)
	r.Header.Set("Session-Id", "shared")
	resolve := func(body string) *sessionResolution {
		var rr responsesRequest
		if err := json.Unmarshal([]byte(body), &rr); err != nil {
			t.Fatal(err)
		}
		req, err := responsesToChat(&rr)
		if err != nil {
			t.Fatal(err)
		}
		return s.resolveSession(r, req)
	}
	chat := resolve(`{"input":"first"}`)
	side := resolve(`{"input":"predict","text":{"format":{"type":"json_schema","schema":{"properties":{"suggestion":{"type":"string"}}}}}}`)
	next := resolve(`{"input":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`)
	if chat.Selection.Key == side.Selection.Key || chat.Selection.Key != next.Selection.Key {
		t.Fatal("suggestion and foreground session not isolated")
	}
	ss := newSessionStore(time.Minute, 4)
	ss.put(chat.Selection.Key, &chatSession{jamID: "main"})
	ss.markTurn(chat.Selection.Key, chat.Footprint, replyDigest("answer", nil), "", "", "")
	if !ss.get(chat.Selection.Key).continues(next.Footprint) {
		t.Fatal("normal follow-up should reuse chat")
	}
	ss.markTurn(chat.Selection.Key, side.Footprint, replyDigest("background", nil), "", "", "")
	if ss.get(chat.Selection.Key).continues(next.Footprint) {
		t.Fatal("divergent history reused background turn")
	}
}
