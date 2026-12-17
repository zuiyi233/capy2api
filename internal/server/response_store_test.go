package server

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestResponseStoreEvictsAndPersistsAcrossRestart(t *testing.T) {
	base := time.Now()
	path := filepath.Join(t.TempDir(), "responses.json")
	s := newResponseStore(time.Hour, 2)
	s.now = func() time.Time { return base }
	s.Put("scope-a", "resp_1", "session-1")
	s.Put("scope-a", "resp_2", "session-2")
	// Updating an existing entry must not evict the other.
	s.Put("scope-a", "resp_1", "session-1b")
	if v, ok := s.Get("scope-a", "resp_2"); !ok || v != "session-2" {
		t.Fatalf("resp_2 lost after update: %q ok=%v", v, ok)
	}
	// Adding a third evicts the oldest (resp_2).
	s.Put("scope-a", "resp_3", "session-3")
	if _, ok := s.Get("scope-a", "resp_2"); ok {
		t.Fatal("oldest response was not evicted")
	}
	if v, ok := s.Get("scope-a", "resp_1"); !ok || v != "session-1b" {
		t.Fatalf("resp_1 = %q ok=%v", v, ok)
	}
	// Scope isolation.
	if _, ok := s.Get("scope-b", "resp_1"); ok {
		t.Fatal("response id crossed scopes")
	}
	if err := s.SaveToFile(path); err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("response snapshot mode = %o, want private", info.Mode().Perm())
	}

	restored := newResponseStore(time.Hour, 10)
	restored.now = func() time.Time { return base.Add(time.Minute) }
	restored.SetPersistPath(path)
	if v, ok := restored.Get("scope-a", "resp_3"); !ok || v != "session-3" {
		t.Fatalf("restored resp_3 = %q ok=%v", v, ok)
	}

	// Entries expire after TTL on the restored store.
	restored.now = func() time.Time { return base.Add(2 * time.Hour) }
	if _, ok := restored.Get("scope-a", "resp_3"); ok {
		t.Fatal("expired response still returned")
	}
}
