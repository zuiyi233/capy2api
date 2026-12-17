package server

import (
	"strings"
	"testing"
	"time"
)

func TestAutoSessionReusesWarmThread(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "first question")})
	turn1 := []chatMessage{msg("system", "SYS"), msg("user", "first question")}
	fp1 := footprintFor(turn1)
	key1 := ss.resolveAuto(anchor, fp1)
	if key1 == "" {
		t.Fatal("resolveAuto returned empty key")
	}
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: fp1.UserCount, lastReqSig: fp1.RequestSig})
	ss.markTurn(key1, fp1, replyDigest("answer one", nil), nextHistorySig(turn1, "answer one", nil), "instr", "sys")

	turn2 := []chatMessage{
		msg("system", "SYS"),
		msg("user", "first question"),
		msg("assistant", "answer one"),
		msg("user", "second question"),
	}
	fp2 := footprintFor(turn2)
	if !fp2.HasAssistant {
		t.Fatal("turn 2 should carry the assistant reply")
	}
	if key2 := ss.resolveAuto(anchor, fp2); key2 != key1 {
		t.Fatalf("warm continuation resolved to %q, want %q", key2, key1)
	}
}

// Two separate chats can open with the same first user message. Once the old
// chat has two or more user turns, a fresh single-message request is a new chat
// and must get a new jam rather than joining the old thread.
func TestNewChatSameOpeningGetsNewThread(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "继续")})
	turn1 := []chatMessage{msg("user", "继续")}
	fp1 := footprintFor(turn1)
	key1 := ss.resolveAuto(anchor, fp1)
	ss.put(key1, &chatSession{jamID: "jam-old", baseKey: anchor, userCount: 2, lastReqSig: "different", lastReplySig: "old-reply"})

	fresh := []chatMessage{msg("user", "继续")}
	if keyNew := ss.resolveAuto(anchor, footprintFor(fresh)); keyNew == key1 {
		t.Fatalf("new single-turn chat reused old multi-turn slot %q", keyNew)
	}
}

// After turn one, a new chat with the same opening prompt returns a different
// assistant message. Lineage matching must route turn two to a fresh slot
// instead of mixing both conversations in the old jam.
func TestLineageMismatchOpensNewSlot(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "hi")})
	turn1 := []chatMessage{msg("user", "hi")}
	fp1 := footprintFor(turn1)
	key1 := ss.resolveAuto(anchor, fp1)
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: 1, lastReqSig: fp1.RequestSig})
	ss.markTurn(key1, fp1, replyDigest("hello A", nil), nextHistorySig(turn1, "hello A", nil), "instr", "sys")

	turn2 := []chatMessage{
		msg("user", "hi"),
		msg("assistant", "hello B"),
		msg("user", "new chat next line"),
	}
	if key2 := ss.resolveAuto(anchor, footprintFor(turn2)); key2 == key1 {
		t.Fatalf("different assistant reply reused slot %q", key2)
	}
}

// Two conversations can share the same opening prompt and even the same last
// assistant reply (for example an identical terse answer or tool call). When
// both slots are still candidates, an incoming request with a different
// history must start a fresh slot instead of guessing one of them.
func TestAmbiguousIdenticalLastReplyDoesNotMerge(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "hi")})
	turn1 := []chatMessage{msg("user", "hi")}
	fp1 := footprintFor(turn1)
	key1 := ss.resolveAuto(anchor, fp1)
	hist1 := nextHistorySig(turn1, "ok", nil)
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: 1, lastReqSig: fp1.RequestSig})
	ss.markTurn(key1, fp1, replyDigest("ok", nil), hist1, "instr", "sys")
	ss.put("slot-2", &chatSession{jamID: "jam-b", baseKey: anchor, userCount: 1, lastReqSig: fp1.RequestSig, lastReplySig: replyDigest("ok", nil), historySig: "different-history"})

	// An exact history match selects the right slot even with two candidates.
	exact := []chatMessage{msg("user", "hi"), msg("assistant", "ok"), msg("user", "next")}
	if key := ss.resolveAuto(anchor, footprintFor(exact)); key != key1 {
		t.Fatalf("exact history resolved to %q, want %q", key, key1)
	}

	// A history matching neither slot must not be attached to either jam.
	turn2 := []chatMessage{
		msg("user", "hi"),
		msg("assistant", "a different earlier reply"),
		msg("user", "follow up"),
		msg("assistant", "ok"),
		msg("user", "next"),
	}
	fp2 := footprintFor(turn2)
	if fp2.LastAssistantSig != replyDigest("ok", nil) {
		t.Fatalf("test setup: last assistant digest = %q", fp2.LastAssistantSig)
	}
	if key2 := ss.resolveAuto(anchor, fp2); key2 == key1 || key2 == "slot-2" {
		t.Fatalf("ambiguous identical last reply reused slot %q", key2)
	}
}

// A first turn with no assistant history always opens a new chat, even when
// another request with identical text was just bound (two clients or two chat
// windows can start with the same prompt at the same time).
func TestIdenticalFirstTurnAlwaysOpensNewThread(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "hello")})
	fp := footprintFor([]chatMessage{msg("user", "hello")})
	key1 := ss.resolveAuto(anchor, fp)
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: 1, lastReqSig: fp.RequestSig})
	ss.markTurn(key1, fp, replyDigest("hi", nil), nextHistorySig([]chatMessage{msg("user", "hello")}, "hi", nil), "instr", "sys")

	if key2 := ss.resolveAuto(anchor, fp); key2 == key1 {
		t.Fatalf("identical first turn reused slot %q instead of starting a new chat", key2)
	}
}

// A continuing conversation whose history was compacted/changed on the client
// must not blindly attach to the old jam by last-reply digest alone.
func TestCompactedHistoryWithSingleSlotStaysWarm(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "task")})
	turn1 := []chatMessage{msg("user", "task"), msg("assistant", "partial"), msg("user", "continue")}
	fp1 := footprintFor([]chatMessage{msg("user", "task")})
	key1 := ss.resolveAuto(anchor, fp1)
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: 1, lastReqSig: fp1.RequestSig})
	ss.markTurn(key1, fp1, replyDigest("answer", nil), nextHistorySig(turn1, "answer", nil), "instr", "sys")

	continuing := []chatMessage{
		msg("user", "task"),
		msg("assistant", "partial"),
		msg("user", "continue"),
		msg("assistant", "answer"),
		msg("user", "next"),
	}
	if key2 := ss.resolveAuto(anchor, footprintFor(continuing)); key2 != key1 {
		t.Fatalf("unchanged history resolved to %q, want %q", key2, key1)
	}
	compacted := []chatMessage{
		msg("user", "task"),
		msg("assistant", "answer"),
		msg("user", "next"),
	}
	// Compaction/tool-result pruning rewrites earlier history. With only one
	// candidate there is no ambiguity, so keep using the warm jam.
	if key3 := ss.resolveAuto(anchor, footprintFor(compacted)); key3 != key1 {
		t.Fatalf("compacted lone lineage resolved to %q, want %q", key3, key1)
	}
}

func TestTranscriptPreservesSystemPromptUnderLimit(t *testing.T) {
	msgs := []chatMessage{
		msg("system", "KEEP_SYSTEM_INSTRUCTIONS"),
		msg("user", strings.Repeat("old filler ", 200)),
		msg("assistant", strings.Repeat("old answer ", 100)),
		msg("user", "THE LAST QUESTION"),
	}
	got := transcriptForLimit(msgs, "DIRECTIVE", 500)
	if !strings.Contains(got, "KEEP_SYSTEM_INSTRUCTIONS") {
		t.Fatalf("system prompt was truncated: %q", got)
	}
	if !strings.Contains(got, "DIRECTIVE") {
		t.Fatalf("directive was truncated: %q", got)
	}
	if !strings.Contains(got, "THE LAST QUESTION") {
		t.Fatalf("newest question was truncated: %q", got)
	}
	if strings.Contains(got, "old filler old filler old filler old filler") {
		t.Fatalf("old history was not trimmed: %q", got)
	}
	if len(got) > 500+32 {
		t.Fatalf("transcript length %d exceeds limit budget", len(got))
	}
}

func TestThreadTitle(t *testing.T) {
	long := strings.Repeat("这是一个很长的标题", 10)
	got := threadTitle([]chatMessage{msg("system", "SYS"), msg("user", "  hello\n world  ")})
	if got != "hello world" {
		t.Fatalf("threadTitle = %q", got)
	}
	got = threadTitle([]chatMessage{msg("user", long)})
	if len([]rune(got)) > 61 {
		t.Fatalf("threadTitle too long: %d runes", len([]rune(got)))
	}
	if threadTitle(nil) != "Agent chat" {
		t.Fatalf("empty title fallback = %q", threadTitle(nil))
	}
}
