package server

import (
	"testing"
	"time"

	"capy2api/internal/config"
)

func TestEarlyStreamInterleavedDeltas(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	e.emitRealtime("阳光")
	e.emitRealtime("里")
	if err := e.emitAuthoritative("阳"); err != nil {
		t.Fatal(err)
	}
	if err := e.emitAuthoritative("光里并"); err != nil {
		t.Fatal(err)
	}
	if err := e.emitAuthoritative("带来温暖"); err != nil {
		t.Fatal(err)
	}
	if got != "阳光里并带来温暖" {
		t.Fatalf("got %q", got)
	}
}

func TestEarlyStreamPublicFirstThenRealtime(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	_ = e.emitAuthoritative("你")
	_ = e.emitAuthoritative("好")
	e.emitRealtime("你好")
	e.emitRealtime("世界")
	if got != "你好世界" {
		t.Fatalf("got %q", got)
	}
}

func TestEarlyStreamSuppressesLateRealtimeAfterPublic(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	_ = e.emitAuthoritative("O")
	_ = e.emitAuthoritative("K")
	e.emitRealtime("OK")
	if got != "OK" {
		t.Fatalf("late realtime duplicated output: %q", got)
	}
}

func TestEarlyStreamPassThroughWithoutRealtime(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	_ = e.emitAuthoritative("你")
	_ = e.emitAuthoritative("好")
	if got != "你好" {
		t.Fatalf("got %q", got)
	}
	e.finish()
	e.emitRealtime("late")
	if got != "你好" {
		t.Fatalf("late realtime chunk leaked after finish: %q", got)
	}
}

func TestEarlyStreamReasoningBeforeAnswer(t *testing.T) {
	var got, reason string
	e := newEarlyStream(func(s string) error { got += s; return nil }, func(s string) error { reason += s; return nil })
	e.emitReasoning("think ")
	e.emitReasoning("more")
	if reason != "think more" {
		t.Fatalf("reasoning=%q", reason)
	}
	e.emitRealtime("answer")
	e.emitReasoning(" late")
	if reason != "think more" {
		t.Fatalf("late reasoning leaked after answer: %q", reason)
	}
	if got != "answer" {
		t.Fatalf("got %q", got)
	}
}

func TestEarlyStreamStatsTrackChunksAndGaps(t *testing.T) {
	e := newEarlyStream(func(string) error { return nil }, func(string) error { return nil })
	e.emitReasoning("think")
	e.emitRealtime("he")
	e.emitRealtime("llo")
	st := e.stats()
	if st.ContentChunks != 2 || st.ContentBytes != 5 || st.OneBlock {
		t.Fatalf("content stats = %+v", st)
	}
	if st.ReasoningChunks != 1 || st.ReasoningBytes != 5 {
		t.Fatalf("reasoning stats = %+v", st)
	}
	if st.FirstContent.IsZero() || st.LastContent.Before(st.FirstContent) {
		t.Fatalf("content timestamps missing: %+v", st)
	}
	time.Sleep(5 * time.Millisecond)
	e.emitRealtime("!")
	if st = e.stats(); st.MaxContentGap < 5*time.Millisecond || st.ContentChunks != 3 {
		t.Fatalf("gap stats = %+v", st)
	}
	one := newEarlyStream(func(string) error { return nil }, nil)
	_ = one.emitAuthoritative("whole answer")
	if st = one.stats(); !st.OneBlock || st.ContentChunks != 1 {
		t.Fatalf("one-block stats = %+v", st)
	}
}

func TestRealtimeTerminalOnlyConfigurable(t *testing.T) {
	cfg := config.Defaults()
	cfg.Realtime.TerminalOnlyModels = []string{"deepseek/", "custom/model"}
	s := New(cfg, nil, nil, nil)
	if !s.realtimeTerminalOnly("deepseek/deepseek-v4.1-flash-ads") || !s.realtimeTerminalOnly("custom/model-v1") {
		t.Fatal("configured prefixes did not match")
	}
	if s.realtimeTerminalOnly("particle/particle-1") {
		t.Fatal("unrelated model matched terminal-only prefix")
	}
	cfg.Realtime.TerminalOnlyModels = nil
	s = New(cfg, nil, nil, nil)
	if s.realtimeTerminalOnly("deepseek/deepseek-v4.1-flash-ads") {
		t.Fatal("empty terminal-only list must disable suppression")
	}
}
