package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/reqlog"
	"capy2api/internal/store"
)

func TestR3AttachmentBudgetPrecheckAndMime(t *testing.T) {
	budget := newMediaBudget(100)
	if err := budget.reserve(60); err != nil {
		t.Fatalf("reserve 60: %v", err)
	}
	if err := budget.reserve(50); !errors.Is(err, errMediaTotalLimit) {
		t.Fatalf("over-budget reserve err = %v, want errMediaTotalLimit", err)
	}
	if err := budget.reserve(40); err != nil {
		t.Fatalf("reserve exact remainder: %v", err)
	}
	payload := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 64))
	if _, _, err := decodeDataURIWithBudget("data:text/plain;base64,"+payload, newMediaBudget(32)); !errors.Is(err, errMediaTotalLimit) {
		t.Fatalf("decode over-budget err = %v, want errMediaTotalLimit", err)
	}

	// Source-level grouping fetches once even when the same URL repeats with
	// different filenames, and content dedup keeps aliases and occurrence count.
	pngURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	content := json.RawMessage(`[
		{"type":"file","file":{"filename":"a.png","file_data":"` + pngURI + `"}},
		{"type":"file","file":{"filename":"b.png","file_data":"` + pngURI + `"}}
	]`)
	s := &Server{}
	media, err := s.prepareTurnMedia(context.Background(), &chatRequest{Messages: []chatMessage{{Role: "user", Content: content}}})
	if err != nil || len(media) != 1 {
		t.Fatalf("dedup media=%+v err=%v", media, err)
	}
	if media[0].Filename != "a.png" || media[0].Occurrences != 2 || len(media[0].Aliases) != 1 || media[0].Aliases[0] != "b.png" {
		t.Fatalf("dedup aliases/occurrences = %+v", media[0])
	}

	cases := []struct {
		name     string
		declared string
		filename string
		data     []byte
		want     string
	}{
		{"json", "", "data.json", []byte(`{"a":1,"b":[2,3]}`), "application/json"},
		{"markdown", "", "notes.md", []byte("# Title\n\nbody\n"), "text/markdown"},
		{"csv", "", "rows.csv", []byte("a,b\n1,2\n"), "text/csv"},
		{"yaml", "", "config.yaml", []byte("a: 1\nb: 2\n"), "application/yaml"},
		{"html", "", "page.html", []byte("<html><body>x</body></html>"), "text/html"},
		{"svg-ext", "", "pic.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "image/svg+xml"},
		{"declared-wins", "application/pdf", "x.json", []byte(`{"a":1}`), "application/pdf"},
		{"octet-falls-back", "application/octet-stream", "data.csv", []byte("a,b\n1,2\n"), "text/csv"},
	}
	for _, tc := range cases {
		if got := resolveFileMediaType(tc.declared, tc.filename, tc.data); got != tc.want {
			t.Errorf("%s: resolveFileMediaType = %q, want %q", tc.name, got, tc.want)
		}
	}
	if _, err := resolveImageMediaType("image/svg+xml", []byte("<html><body>not svg</body></html>")); err == nil {
		t.Fatal("HTML disguised as SVG accepted")
	}
	if mt, err := resolveImageMediaType("image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)); err != nil || mt != "image/svg+xml" {
		t.Fatalf("valid svg = %q err=%v", mt, err)
	}
}

func TestR3AnthropicContentAndToolResultAttachments(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(tinyPNG)
	raw := `{"model":"m","messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"inspect","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"call_1","content":[
				{"type":"text","text":"look at these"},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngB64 + `"}},
				{"type":"document","title":"spec.html","source":{"type":"content","media_type":"text/html","content":[{"type":"text","text":"<html><body>spec</body></html>"}]}}
			]}
		]},
		{"role":"user","content":[{"type":"text","text":"continue"},{"type":"document","title":"inline.csv","source":{"type":"content","media_type":"text/csv","content":"a,b\n1,2\n"}}]}
	]}`
	var ar anthropicRequest
	if err := json.Unmarshal([]byte(raw), &ar); err != nil {
		t.Fatal(err)
	}
	creq, err := anthropicToChat(&ar)
	if err != nil {
		t.Fatal(err)
	}
	var toolMsg *chatMessage
	for i := range creq.Messages {
		if creq.Messages[i].Role == "tool" {
			toolMsg = &creq.Messages[i]
		}
	}
	if toolMsg == nil || len(toolMsg.Images) != 1 || len(toolMsg.Files) != 1 {
		t.Fatalf("anthropic tool_result message = %+v", toolMsg)
	}
	if textContent(toolMsg.Content) != "look at these" {
		t.Fatalf("tool result text = %q", textContent(toolMsg.Content))
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(toolMsg.Files[0].URL, "data:text/html;base64,"))
	if err != nil || !strings.Contains(string(decoded), "spec") {
		t.Fatalf("document content source URL=%q decoded=%q err=%v", toolMsg.Files[0].URL, decoded, err)
	}
	last := creq.Messages[len(creq.Messages)-1]
	if len(last.Files) != 1 || last.Files[0].MediaType != "text/csv" {
		t.Fatalf("user document content source = %+v", last)
	}
}

func TestR3ResponsesToolOutputEmbeddedAttachments(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(tinyPNG)
	htmlB64 := base64.StdEncoding.EncodeToString([]byte("<html><body>report</body></html>"))
	raw := `{"model":"local","input":[
		{"type":"function_call","call_id":"call_1","name":"inspect","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":[
			{"type":"input_text","text":"tool output"},
			{"type":"input_image","image_url":"data:image/png;base64,` + pngB64 + `"},
			{"type":"input_file","filename":"report.html","file_data":"data:text/html;base64,` + htmlB64 + `"}
		]}
	]}`
	var rr responsesRequest
	if err := json.Unmarshal([]byte(raw), &rr); err != nil {
		t.Fatal(err)
	}
	creq, err := responsesToChat(&rr)
	if err != nil {
		t.Fatal(err)
	}
	if len(creq.Messages) != 2 || creq.Messages[1].Role != "tool" {
		t.Fatalf("responses messages = %+v", creq.Messages)
	}
	tm := creq.Messages[1]
	if len(tm.Images) != 1 || len(tm.Files) != 1 || textContent(tm.Content) != "tool output" {
		t.Fatalf("responses tool attach = %+v", tm)
	}
	media, err := (&Server{}).prepareTurnMedia(context.Background(), creq)
	if err != nil || len(media) != 2 {
		t.Fatalf("responses tool media=%+v err=%v", media, err)
	}
	// A continuation with only tool outputs (no user message) must still expose
	// the embedded attachments as the current turn media.
	onlyTool := &chatRequest{Messages: creq.Messages[1:]}
	media2, err := (&Server{}).prepareTurnMedia(context.Background(), onlyTool)
	if err != nil || len(media2) != 2 {
		t.Fatalf("tool-only turn media=%+v err=%v", media2, err)
	}
}

func TestR3HistoryMediaSkipsBadAndReusesFreshCache(t *testing.T) {
	s := &Server{}
	pngURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	png2 := append(append([]byte{}, tinyPNG...), 1)
	pngURI2 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png2)
	history := []chatMessage{
		{Role: "user", Images: []chatImage{{URL: "http://127.0.0.1:1/bad.png"}}, Files: []chatImage{{Kind: "file", Filename: "old.txt", URL: "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte("old"))}}},
		{Role: "assistant", Content: jsonString("ok")},
		{Role: "user", Images: []chatImage{{URL: pngURI2}}},
		{Role: "assistant", Content: jsonString("seen")},
		{Role: "user", Content: jsonString("latest"), Images: []chatImage{{URL: pngURI}}},
	}
	req := &chatRequest{
		Messages:  history,
		turnMedia: []resolvedMedia{{Filename: "cur.png", MediaType: "image/png", Data: tinyPNG}},
	}
	all := s.freshJamMedia(context.Background(), req)
	if len(all) != 3 {
		t.Fatalf("freshJamMedia = %+v, want history 2 + current 1", all)
	}
	if all[0].Filename != "old.txt" || all[1].MediaType != "image/png" || all[2].Filename != "cur.png" {
		t.Fatalf("freshJamMedia order/content = %+v", all)
	}
	if all[1].Filename == "cur.png" {
		t.Fatalf("current attachment leaked into history: %+v", all)
	}
	again := s.freshJamMedia(context.Background(), req)
	if len(again) != 3 || len(req.historyMedia) != 2 {
		t.Fatalf("freshJamMedia cache mismatch: again=%d history=%d", len(again), len(req.historyMedia))
	}
	// Budget-limited non-strict batch never exceeds the provided budget.
	atts := []chatImage{
		{Kind: "file", Filename: "a.txt", URL: "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte("aaaaaaaaaa"))},
		{Kind: "file", Filename: "b.txt", URL: "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte("bbbbbbbbbb"))},
	}
	out, err := resolveMediaBatch(context.Background(), atts, newMediaBudget(10), 2, false)
	if err != nil || len(out) > 1 {
		t.Fatalf("budget-limited batch len=%d err=%v", len(out), err)
	}
}

func TestR3UploadTurnMediaAliasesAndDedup(t *testing.T) {
	var declares, puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/files":
			declares.Add(1)
			var body struct {
				Files []map[string]any `json:"files"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			count := len(body.Files)
			targets := make([]map[string]any, 0, count)
			for i := 0; i < count; i++ {
				targets = append(targets, map[string]any{
					"fileId": fmt.Sprintf("file_%d", i), "url": "http://" + r.Host + fmt.Sprintf("/put/%d", i),
					"expiresAt": "2026-12-18T00:00:00Z",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"targets": targets})
		default:
			if strings.HasPrefix(r.URL.Path, "/put/") {
				puts.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	s := &Server{cfg: cfg}
	files, err := s.uploadTurnMedia(context.Background(), "capy_test", []resolvedMedia{
		{
			Filename: "first.txt", Aliases: []string{"alias.txt"}, Occurrences: 2,
			MediaType: "text/plain", Data: []byte("hello"),
		},
		{
			Filename: "copy.txt", MediaType: "text/plain", Data: []byte("hello"),
		},
	})
	if err != nil {
		t.Fatalf("uploadTurnMedia: %v", err)
	}
	if declares.Load() != 1 || puts.Load() != 1 {
		t.Fatalf("declares=%d puts=%d, want 1/1", declares.Load(), puts.Load())
	}
	// Upstream rejects duplicate fileId entries in one message, so dedup keeps
	// one file reference and moves aliases/occurrence counts into the prompt note.
	if len(files) != 1 || files[0].Name != "first.txt" || files[0].FileID == "" {
		t.Fatalf("uploaded unique files = %+v", files)
	}
	note := attachmentAliasNote([]resolvedMedia{{
		Filename: "first.txt", Aliases: []string{"alias.txt"}, Occurrences: 2,
	}})
	if !strings.Contains(note, "first.txt") || !strings.Contains(note, "alias.txt") || !strings.Contains(note, "2 times") {
		t.Fatalf("alias note = %q", note)
	}
	if attachmentAliasNote([]resolvedMedia{{Filename: "only.txt", Occurrences: 1}}) != "" {
		t.Fatal("alias note should be empty without aliases/duplicates")
	}
}

func TestR3ResponseStoreBackupRecoveryCycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "responses.json")
	st := newResponseStore(time.Hour, 100)
	st.Put("s1", "resp_1", "session_1")
	if err := st.SaveToFile(path); err != nil {
		t.Fatal(err)
	}
	st.Put("s1", "resp_2", "session_2")
	if err := st.SaveToFile(path); err != nil {
		t.Fatal(err)
	}
	validBak := func() bool {
		data, err := os.ReadFile(path + ".bak")
		if err != nil {
			return false
		}
		var doc map[string]any
		return json.Unmarshal(data, &doc) == nil
	}
	if !validBak() {
		t.Fatal("expected valid .bak after second save")
	}

	if err := os.WriteFile(path, []byte("{corrupt-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered := newResponseStore(time.Hour, 100)
	recovered.SetPersistPath(path)
	if got, ok := recovered.Get("s1", "resp_1"); !ok || got != "session_1" {
		t.Fatalf("recovery missing resp_1: %q %v", got, ok)
	}
	corrupts, _ := filepath.Glob(path + ".corrupt-*")
	if len(corrupts) != 1 {
		t.Fatalf("quarantined files = %v, want 1", corrupts)
	}
	if !validBak() {
		t.Fatal("backup damaged by recovery")
	}
	recovered.Put("s1", "resp_new", "session_new")
	if err := recovered.SaveToFile(path); err != nil {
		t.Fatal(err)
	}
	if !validBak() {
		t.Fatal("backup damaged by save after recovery")
	}
	primary := newResponseStore(time.Hour, 100)
	primary.SetPersistPath(path)
	if got, ok := primary.Get("s1", "resp_1"); !ok || got != "session_1" {
		t.Fatalf("primary after recovery missing resp_1: %q %v", got, ok)
	}
	if got, ok := primary.Get("s1", "resp_new"); !ok || got != "session_new" {
		t.Fatalf("primary after recovery missing resp_new: %q %v", got, ok)
	}

	// Corrupt the primary again, recover from .bak once more, then save while
	// corrupt to ensure SaveToFile never rotates corrupt bytes over a good backup.
	if err := os.WriteFile(path, []byte("{corrupt-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered2 := newResponseStore(time.Hour, 100)
	recovered2.SetPersistPath(path)
	if _, ok := recovered2.Get("s1", "resp_1"); !ok {
		t.Fatal("second recovery missing resp_1")
	}
	corrupts, _ = filepath.Glob(path + ".corrupt-*")
	if len(corrupts) != 2 {
		t.Fatalf("quarantined files after second recovery = %v, want 2", corrupts)
	}
	if err := os.WriteFile(path, []byte("{corrupt-3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recovered2.SaveToFile(path); err != nil {
		t.Fatal(err)
	}
	if !validBak() {
		t.Fatal("corrupt primary overwrote good backup")
	}
	again := newResponseStore(time.Hour, 100)
	again.SetPersistPath(path)
	if got, ok := again.Get("s1", "resp_1"); !ok || got != "session_1" {
		t.Fatalf("primary after corrupt-save missing resp_1: %q %v", got, ok)
	}
	corrupts, _ = filepath.Glob(path + ".corrupt-*")
	if len(corrupts) != 3 {
		t.Fatalf("quarantined files after corrupt save = %v, want 3", corrupts)
	}
}

func TestR3LifetimeCountersAndMetrics(t *testing.T) {
	rl := reqlog.New(reqlog.Config{})
	for i := 0; i < 120; i++ {
		rl.Begin()
		ev := reqlog.Event{
			RequestID: fmt.Sprintf("req-%d", i), Model: "m1", KeyName: "k1",
			OK: i%3 != 0, DurationMs: 10, Status: 200, Stream: true,
			ContentChunks: 3, ReasoningChunks: 1, StreamReconnects: 1,
		}
		if i == 0 {
			ev.CacheInputTokens = 100
			ev.CacheReadTokens = 40
		}
		rl.Record(ev)
	}
	// Pending cache update applied at Record time, plus an in-ring update.
	rl.UpdateCache("req-pending", reqlog.CacheUpdate{InputTokens: 50, CacheReadTokens: 20})
	rl.Begin()
	rl.Record(reqlog.Event{RequestID: "req-pending", Model: "m2", KeyName: "k2", OK: true, DurationMs: 20})
	rl.Begin()
	rl.Record(reqlog.Event{RequestID: "req-live", Model: "m2", KeyName: "k2", OK: true, DurationMs: 20})
	rl.UpdateCache("req-live", reqlog.CacheUpdate{InputTokens: 70, CacheReadTokens: 30})

	lt := rl.Lifetime()
	if lt.Completed != 122 || lt.Succeeded != 82 || lt.Failed != 40 {
		t.Fatalf("lifetime totals = %+v", lt)
	}
	if lt.ByModel["m1"].Requests != 120 || lt.ByModel["m1"].CacheSamples != 1 {
		t.Fatalf("m1 lifetime = %+v", lt.ByModel["m1"])
	}
	if lt.ByModel["m2"].CacheSamples != 2 || lt.ByModel["m2"].CacheInputTokens != 120 || lt.ByModel["m2"].CacheReadTokens != 50 {
		t.Fatalf("m2 lifetime cache = %+v", lt.ByModel["m2"])
	}
	if lt.ByModel["m1"].StreamTurns != 120 || lt.ByModel["m1"].ContentChunksTotal != 360 || lt.ByModel["m1"].ReconnectsTotal != 120 {
		t.Fatalf("m1 stream lifetime = %+v", lt.ByModel["m1"])
	}
	if lt.ByKey["k1"].Requests != 120 || lt.ByKey["k2"].Requests != 2 {
		t.Fatalf("lifetime by key = %+v", lt.ByKey)
	}
	snap := rl.Snapshot()
	if snap.ByModel["m1"].Requests != 98 {
		t.Fatalf("window m1 requests = %d, want 98", snap.ByModel["m1"].Requests)
	}

	s := newAdminTestServer(t)
	s.SetRequestLog(rl)
	out := s.renderMetrics()
	for _, want := range []string{
		"capy2api_requests_completed_total 122",
		"capy2api_requests_succeeded_total 82",
		"capy2api_requests_failed_total 40",
		`capy2api_model_requests_total{model="m1"} 120`,
		`capy2api_model_requests_window{model="m1"} 98`,
		`capy2api_model_stream_turns_total{model="m1"} 120`,
		`capy2api_cache_collector_skipped_total 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

func TestR3PrepareChatValidationBeforeMediaFetch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cfg := config.Defaults()
	cfg.Models.AdsOnly = false
	cfg.Models.Allow = []string{"allowed/model"}
	s := New(cfg, nil, nil, nil)
	content := json.RawMessage(`[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"` + srv.URL + `/cat.png"}}]`)
	makeReq := func(model string) *chatRequest {
		return &chatRequest{Model: model, Messages: []chatMessage{{Role: "user", Content: content}}}
	}

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if _, _, _, aerr := s.prepareChat(r, makeReq("blocked/model")); aerr == nil || aerr.Status != http.StatusForbidden || aerr.Code != "model_not_allowed" {
		t.Fatalf("blocked model aerr = %+v", aerr)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked model fetched attachment %d time(s)", hits.Load())
	}

	id := &keyIdentity{name: "k", scope: "key-scope", models: map[string]bool{"only/allowed": true}}
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r2 = r2.WithContext(context.WithValue(r2.Context(), keyCtxKey{}, id))
	if _, _, _, aerr := s.prepareChat(r2, makeReq("allowed/model")); aerr == nil || aerr.Status != http.StatusForbidden || aerr.Code != "model_not_allowed" {
		t.Fatalf("key model restriction aerr = %+v", aerr)
	}
	if hits.Load() != 0 {
		t.Fatalf("key-disallowed model fetched attachment %d time(s)", hits.Load())
	}

	tcReq := makeReq("allowed/model")
	tcReq.Tools = json.RawMessage(weatherToolJSON)
	tcReq.ToolChoice = json.RawMessage(`{"type":"function","function":{"name":"missing"}}`)
	r3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if _, _, _, aerr := s.prepareChat(r3, tcReq); aerr == nil || aerr.Status != http.StatusBadRequest || aerr.Code != "invalid_tool_choice" {
		t.Fatalf("invalid tool_choice aerr = %+v", aerr)
	}
	if hits.Load() != 0 {
		t.Fatalf("invalid tool_choice fetched attachment %d time(s)", hits.Load())
	}
}

func TestR3StreamingUsageWaitAndCollectorSemaphore(t *testing.T) {
	if got := config.Defaults().Upstream.StreamingUsageWait.Std(); got != 1500*time.Millisecond {
		t.Fatalf("default streaming usage wait = %s, want 1.5s", got)
	}
	cfg := config.Defaults()
	cfg.Upstream.StreamingUsageWait = config.Duration(15 * time.Millisecond)
	cfg.Upstream.StreamingUsageWaitByModel = map[string]config.Duration{
		"deepseek/":              config.Duration(20 * time.Millisecond),
		"deepseek/deepseek-v4.1": config.Duration(50 * time.Millisecond),
		"zai/":                   config.Duration(-time.Second),
	}
	s := New(cfg, nil, nil, nil)
	for model, want := range map[string]time.Duration{
		"deepseek/deepseek-v4.1-flash": 50 * time.Millisecond,
		"deepseek/other":               20 * time.Millisecond,
		"zai/glm-5.3-flash":            0,
		"particle/particle-1":          15 * time.Millisecond,
	} {
		if got := s.streamingUsageWaitFor(model); got != want {
			t.Errorf("streamingUsageWaitFor(%q) = %s, want %s", model, got, want)
		}
	}

	collector := New(config.Defaults(), nil, nil, nil)
	collector.cacheCollectorSem = make(chan struct{}, 1)
	collector.cacheCollectorSem <- struct{}{}
	collector.collectTurnCache(&store.Account{UID: "user_1"}, "jwt", "org", "jam", "key", "req", false, "", 0, time.Now(), nil, "aff")
	if got := collector.cacheCollectorDrops.Load(); got != 1 {
		t.Fatalf("cacheCollectorDrops = %d, want 1", got)
	}
	if len(collector.cacheCollectorSem) != 1 {
		t.Fatalf("saturated semaphore changed len = %d", len(collector.cacheCollectorSem))
	}
}
