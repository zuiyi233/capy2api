package server

import (
	"strings"
	"testing"
)

func TestEarlyStreamDivergenceIsCountedAndStopsSource(t *testing.T) {
	var out strings.Builder
	e := newEarlyStream(func(s string) error {
		out.WriteString(s)
		return nil
	}, nil)
	e.reqID = "req-test"
	diverged := 0
	var source string
	e.onDivergence = func(s string) {
		diverged++
		source = s
	}
	if err := e.emitAuthoritative("hello"); err != nil {
		t.Fatal(err)
	}
	e.emitRealtime("goodbye world")
	// Once stopped, further realtime chunks are ignored and not recounted.
	e.emitRealtime(" extra")
	st := e.stats()
	if st.Divergences != 1 || diverged != 1 || source != "rt" {
		t.Fatalf("divergences stats=%d callback=%d source=%q, want 1/1/rt", st.Divergences, diverged, source)
	}
	if out.String() != "hello" {
		t.Fatalf("client-visible output = %q, want hello", out.String())
	}
	if st.RtBytes != 0 || st.PubBytes != 5 {
		t.Fatalf("byte counters rt=%d pub=%d, want 0/5", st.RtBytes, st.PubBytes)
	}
}

func TestEarlyStreamMatchingSourcesMergeWithoutDivergence(t *testing.T) {
	var out strings.Builder
	e := newEarlyStream(func(s string) error {
		out.WriteString(s)
		return nil
	}, nil)
	if err := e.emitAuthoritative("hello"); err != nil {
		t.Fatal(err)
	}
	e.emitRealtime("hello world")
	st := e.stats()
	if st.Divergences != 0 || out.String() != "hello world" {
		t.Fatalf("divergences=%d out=%q, want 0/hello world", st.Divergences, out.String())
	}
	if st.ContentChunks != 2 || st.OneBlock {
		t.Fatalf("chunks=%d oneBlock=%v, want 2/false", st.ContentChunks, st.OneBlock)
	}
}
