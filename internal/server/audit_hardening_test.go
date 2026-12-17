package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"capy2api/internal/config"
	"capy2api/internal/reqlog"
)

func TestPrepareTurnMediaSupportsHTMLSVGPDF(t *testing.T) {
	s := New(config.Defaults(), nil, nil, nil)
	html := base64.StdEncoding.EncodeToString([]byte("<!doctype html><html><body>hi</body></html>"))
	svg := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="10" height="10"/></svg>`))
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n1 0 obj<<>>endobj\n%%EOF\n"))
	content := json.RawMessage(`[
		{"type":"text","text":"inspect these files"},
		{"type":"file","file":{"filename":"../../\r\npage.html","file_data":"data:text/html;base64,` + html + `"}},
		{"type":"image_url","image_url":{"url":"data:image/svg+xml;base64,` + svg + `"}},
		{"type":"file","file":{"filename":"doc.pdf","file_data":"data:application/pdf;base64,` + pdf + `"}}
	]`)
	req := &chatRequest{Messages: []chatMessage{{Role: "user", Content: content}}}
	media, err := s.prepareTurnMedia(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareTurnMedia: %v", err)
	}
	if len(media) != 3 {
		t.Fatalf("resolved %d attachments, want 3", len(media))
	}
	byType := map[string]resolvedMedia{}
	for _, m := range media {
		byType[m.MediaType] = m
	}
	if m, ok := byType["text/html"]; !ok || m.Filename != "page.html" || !strings.Contains(string(m.Data), "<html>") {
		t.Fatalf("html attachment = %+v", m)
	}
	if m, ok := byType["image/svg+xml"]; !ok || m.Filename != "image-1.svg" {
		t.Fatalf("svg attachment = %+v", m)
	}
	if m, ok := byType["application/pdf"]; !ok || m.Filename != "doc.pdf" || !strings.HasPrefix(string(m.Data), "%PDF") {
		t.Fatalf("pdf attachment = %+v", m)
	}
	// A raw base64 HTML file with no declared media type is typed from its
	// filename extension instead of being rejected.
	rawFile := json.RawMessage(`[{"type":"file","file":{"filename":"notes.html","file_data":"` + html + `"}}]`)
	req2 := &chatRequest{Messages: []chatMessage{{Role: "user", Content: rawFile}}}
	media2, err := s.prepareTurnMedia(context.Background(), req2)
	if err != nil || len(media2) != 1 || media2[0].MediaType != "text/html" {
		t.Fatalf("raw html file media=%+v err=%v", media2, err)
	}
}

func TestPrepareTurnMediaDeduplicatesAndRejectsHostedFileID(t *testing.T) {
	s := New(config.Defaults(), nil, nil, nil)
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	content := json.RawMessage(`[
		{"type":"image_url","image_url":{"url":"data:image/png;base64,` + png + `"}},
		{"type":"file","file":{"filename":"copy.png","file_data":"data:image/png;base64,` + png + `"}}
	]`)
	req := &chatRequest{Messages: []chatMessage{{Role: "user", Content: content}}}
	media, err := s.prepareTurnMedia(context.Background(), req)
	if err != nil {
		t.Fatalf("duplicate attachments rejected: %v", err)
	}
	if len(media) != 1 {
		t.Fatalf("dedup kept %d attachments, want 1", len(media))
	}

	bad := json.RawMessage(`[{"type":"file","file":{"file_id":"file-abc123"}}]`)
	reqBad := &chatRequest{Messages: []chatMessage{{Role: "user", Content: bad}}}
	_, err = s.prepareTurnMedia(context.Background(), reqBad)
	if err == nil || !errors.Is(err, errInvalidMedia) || !strings.Contains(err.Error(), "hosted file_id") || !strings.Contains(err.Error(), "file_data") {
		t.Fatalf("file_id error = %v", err)
	}

	disguised := json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + htmlB64() + `"}}]`)
	_, err = s.prepareTurnMedia(context.Background(), &chatRequest{Messages: []chatMessage{{Role: "user", Content: disguised}}})
	if err == nil || !errors.Is(err, errInvalidMedia) {
		t.Fatalf("HTML disguised as image error = %v", err)
	}
}

func htmlB64() string {
	return base64.StdEncoding.EncodeToString([]byte("<html><body>not an image</body></html>"))
}

func TestMimeNormalizationAndFilenameSanitizing(t *testing.T) {
	if got := normalizeMimeType("Text/HTML; charset=utf-8"); got != "text/html" {
		t.Fatalf("normalizeMimeType = %q", got)
	}
	if got := normalizeMimeType("text/html\r\nX-Injected: 1"); got != "" {
		t.Fatalf("header injection normalized to %q, want empty", got)
	}
	if got := sanitizeFilename(`C:\tmp\..\a` + "\x00" + "b.svg"); got != "ab.svg" {
		t.Fatalf("sanitizeFilename = %q, want ab.svg", got)
	}
	long := strings.Repeat("中", 100) + ".html"
	got := sanitizeFilename(long)
	if len(got) > 200 || !utf8.ValidString(got) || !strings.HasSuffix(got, ".html") {
		t.Fatalf("long filename = %q (%d bytes)", got, len(got))
	}
	mt := resolveFileMediaType("Application/PDF; charset=binary", "x.bin", []byte("%PDF-1.4"))
	if mt != "application/pdf" {
		t.Fatalf("resolveFileMediaType = %q, want application/pdf", mt)
	}
}

func TestAnthropicAndResponsesAttachments(t *testing.T) {
	doc := base64.StdEncoding.EncodeToString([]byte("<html><body>x</body></html>"))
	araw := `{"model":"m","stream":true,"messages":[{"role":"user","content":[
		{"type":"document","title":"page.html","source":{"type":"base64","media_type":"text/html","data":"` + doc + `"}},
		{"type":"document","title":"notes.txt","source":{"type":"text","media_type":"text/plain","data":"hello notes"}},
		{"type":"image","source":{"type":"base64","media_type":"image/svg+xml","data":"` + base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)) + `"}}
	]}]}`
	var ar anthropicRequest
	if err := json.Unmarshal([]byte(araw), &ar); err != nil {
		t.Fatal(err)
	}
	req, err := anthropicToChat(&ar)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Files) != 2 || len(req.Messages[0].Images) != 1 {
		t.Fatalf("anthropic attachments: %+v", req.Messages)
	}
	if req.Messages[0].Files[0].MediaType != "text/html" || !strings.HasPrefix(req.Messages[0].Files[0].URL, "data:text/html;base64,") {
		t.Fatalf("anthropic document = %+v", req.Messages[0].Files[0])
	}

	rraw := `{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"check"},
		{"type":"input_file","filename":"page.html","file_data":"data:text/html;base64,` + doc + `"},
		{"type":"input_image","image_url":"data:image/png;base64,` + "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=" + `"}
	]}]}`
	var rr responsesRequest
	if err := json.Unmarshal([]byte(rraw), &rr); err != nil {
		t.Fatal(err)
	}
	creq, err := responsesToChat(&rr)
	if err != nil {
		t.Fatal(err)
	}
	if len(creq.Messages) != 1 || len(creq.Messages[0].Files) != 1 || len(creq.Messages[0].Images) != 1 {
		t.Fatalf("responses attachments: %+v", creq.Messages)
	}
	s := New(config.Defaults(), nil, nil, nil)
	media, err := s.prepareTurnMedia(context.Background(), creq)
	if err != nil || len(media) != 2 {
		t.Fatalf("responses prepareTurnMedia media=%+v err=%v", media, err)
	}
}

func TestKeyScopeStableAcrossRenameAndMasterProtected(t *testing.T) {
	s := newAdminTestServer(t)
	auth := func(token string) (*keyIdentity, bool) {
		r := &http.Request{Header: http.Header{}}
		r.Header.Set("Authorization", "Bearer "+token)
		return s.keys.authenticate(r)
	}
	named, ok := auth("named-secret")
	if !ok || named.scope == "" || named.scope == "default" || !strings.HasPrefix(named.scope, "key-") {
		t.Fatalf("named identity = %+v ok=%v", named, ok)
	}
	master, ok := auth("master-secret")
	if !ok || master.scope != "default" || master.name != "default" {
		t.Fatalf("master identity = %+v ok=%v", master, ok)
	}
	if err := s.SetAPIKeys([]config.APIKeySpec{{Name: "renamed", Key: "named-secret"}}); err != nil {
		t.Fatal(err)
	}
	renamed, ok := auth("named-secret")
	if !ok || renamed.scope != named.scope {
		t.Fatalf("scope changed across rename: %q -> %q", named.scope, renamed.scope)
	}
	if err := s.SetAPIKeys([]config.APIKeySpec{{Name: "default", Key: "other-secret"}}); err == nil {
		t.Fatal("reserved key name accepted")
	}
	if _, ok := auth("named-secret"); !ok {
		t.Fatal("failed SetAPIKeys replaced working keys")
	}
}

func TestResponseStorePersistBackupFallbackMergeAndCompaction(t *testing.T) {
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
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered := newResponseStore(time.Hour, 100)
	recovered.SetPersistPath(path)
	if got, ok := recovered.Get("s1", "resp_1"); !ok || got != "session_1" {
		t.Fatalf("backup recovery missing resp_1: %q %v", got, ok)
	}

	// SetPersistPath merges disk entries with an in-memory Put instead of
	// overwriting it.
	merged := newResponseStore(time.Hour, 100)
	merged.Put("s1", "resp_mem", "session_mem")
	merged.SetPersistPath(path)
	if got, ok := merged.Get("s1", "resp_mem"); !ok || got != "session_mem" {
		t.Fatalf("merge lost in-memory entry: %q %v", got, ok)
	}
	if got, ok := merged.Get("s1", "resp_1"); !ok || got != "session_1" {
		t.Fatalf("merge lost disk entry: %q %v", got, ok)
	}

	compact := newResponseStore(time.Hour, 10)
	for i := 0; i < 500; i++ {
		compact.Put("s1", "hot", "session")
	}
	compact.mu.Lock()
	heapLen := compact.exp.Len()
	itemLen := len(compact.items)
	compact.mu.Unlock()
	if itemLen != 1 || heapLen > 2*itemLen+64 {
		t.Fatalf("expiry heap grew unbounded: heap=%d items=%d", heapLen, itemLen)
	}
}

func TestResponseStoreConcurrentPutAndSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "responses.json")
	st := newResponseStore(time.Hour, 500)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				st.Put("s", "resp_"+string(rune('a'+w))+string(rune('0'+i%10)), "sess")
				if i%10 == 0 {
					_ = st.SaveToFile(path)
				}
			}
		}(w)
	}
	wg.Wait()
	if err := st.SaveToFile(path); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, ".responses-*.tmp"))
	if len(matches) != 0 {
		t.Fatalf("leftover temp files: %v", matches)
	}
}

type failingResponseWriter struct {
	h http.Header
}

func (f *failingResponseWriter) Header() http.Header       { return f.h }
func (f *failingResponseWriter) WriteHeader(int)           {}
func (f *failingResponseWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (f *failingResponseWriter) Flush()                    {}

func TestSSEWriteFailureReportsOnceAndStopsWrites(t *testing.T) {
	w := &failingResponseWriter{h: http.Header{}}
	st := newSSEStream(w)
	var fired atomic.Int32
	st.onWriteErr = func() { fired.Add(1) }
	st.reqID = "req-fail"
	st.send("message", map[string]any{"delta": "hello"})
	if st.Err() == nil {
		t.Fatal("write failure was not recorded")
	}
	st.sendRaw("hello")
	if got := fired.Load(); got != 1 {
		t.Fatalf("onWriteErr fired %d times, want 1", got)
	}
}

func TestMetricsEscapingAndGlobalDiagnostics(t *testing.T) {
	if got := promEscapeLabel("a\"b\\c\nd\te"); got != `a\"b\\c\nd e` {
		t.Fatalf("promEscapeLabel = %q", got)
	}
	s := newAdminTestServer(t)
	rl := reqlog.New(reqlog.Config{})
	rl.Begin()
	rl.Record(reqlog.Event{
		RequestID: "req-x", Model: `m"x`, OK: true, Stream: true,
		ContentChunks: 1, StreamOneBlock: true, CacheInputTokens: 100, CacheReadTokens: 50,
	})
	s.SetRequestLog(rl)
	s.realtimeSlowDrops.Store(3)
	s.realtimeResubscribes.Store(2)
	s.invalidToolCalls.Store(4)
	out := s.renderMetrics()
	for _, want := range []string{
		`capy2api_model_stream_one_block_turns_total{model="m\"x"} 1`,
		`capy2api_model_cache_hit_rate{model="m\"x"} 0.5`,
		"capy2api_realtime_slow_subscriber_drops_total 3",
		"capy2api_realtime_resubscribes_total 2",
		"capy2api_invalid_tool_calls_total 4",
		"# HELP capy2api_model_stream_turns_total",
		"# TYPE capy2api_model_stream_turns_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(out, `{model="m"x"}`) {
		t.Fatal("unescaped label value in metrics")
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "# HELP ") {
			name := strings.Fields(line)[2]
			if seen[name] {
				t.Errorf("duplicate HELP line for %s", name)
			}
			seen[name] = true
		}
	}
}

func TestToolSpecsStableAndProseSentinelNotToolCall(t *testing.T) {
	a := toolSpec{Name: "zeta", Description: "z", Parameters: json.RawMessage(`{"b":1,"a":2}`)}
	b := toolSpec{Name: "alpha", Description: "a", Parameters: json.RawMessage(`{"type":"object"}`)}
	d1 := toolBridgeDirective([]toolSpec{a, b})
	d2 := toolBridgeDirective([]toolSpec{b, a})
	if d1 != d2 {
		t.Fatal("tool directive changed with input order")
	}
	if got := toolNames([]toolSpec{a, b}); got != "alpha, zeta" {
		t.Fatalf("toolNames = %q", got)
	}
	prose := `The JSON key "capy_tool_call" was mentioned in the docs, but there is no object here.`
	if _, matched, err := parseToolCalls(prose, []toolSpec{a, b}); matched || err != nil {
		t.Fatalf("prose with sentinel matched=%v err=%v", matched, err)
	}
	calls, matched, err := parseToolCalls(`{"capy_tool_call":{"name":"alpha","arguments":{}}}`, []toolSpec{a, b})
	if !matched || err != nil || len(calls) != 1 || calls[0].Function.Name != "alpha" {
		t.Fatalf("valid envelope calls=%+v matched=%v err=%v", calls, matched, err)
	}
	if _, _, err := parseToolCallsPolicy(`{"capy_tool_calls":[{"name":"alpha","arguments":{}},{"name":"zeta","arguments":{}}]}`, []toolSpec{a, b}, toolPolicy{Mode: toolChoiceAuto, Parallel: false}); !errors.Is(err, errInvalidToolCall) {
		t.Fatalf("parallel=false accepted multiple calls: %v", err)
	}
}
