package server

import (
	"encoding/json"
	"strings"
	"testing"
)

const nativeTestToolsJSON = `[
  {"type":"function","function":{
    "name":"get_weather",
    "description":"Get weather for a city",
    "parameters":{
      "type":"object",
      "properties":{"city":{"type":"string"},"days":{"type":"integer"}},
      "required":["city"],
      "additionalProperties":false
    }
  }},
  {"type":"function","function":{
    "name":"run_bash",
    "description":"Run a shell command on the user's machine",
    "parameters":{
      "type":"object",
      "properties":{"command":{"type":"string"},"timeout":{"type":"integer"}},
      "required":["command"],
      "additionalProperties":false
    }
  }}
]`

func nativeTestSpecs() []toolSpec { return parseToolSpecs(json.RawMessage(nativeTestToolsJSON)) }

func TestNativeToolResolverMatching(t *testing.T) {
	r := newNativeToolResolver(nativeTestSpecs())
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"exact", "get_weather", "get_weather", true},
		{"case-insensitive", "Get_Weather", "get_weather", true},
		{"family alias for bash", "bash", "run_bash", true},
		{"family alias for shell", "shell", "run_bash", true},
		{"registered family name", "weather", "", false},
		{"reserved internal", "message_user", "", false},
		{"reserved todo", "update_todo_list", "", false},
		{"unknown", "make_coffee", "", false},
	}
	for _, c := range cases {
		got, ok := r.lookup(c.in)
		if ok != c.ok || (ok && got.Name != c.want) {
			t.Errorf("%s: lookup(%q) = %q,%v want %q,%v", c.name, c.in, got.Name, ok, c.want, c.ok)
		}
	}
	if _, ok := r.resolve("message_user", json.RawMessage(`{"state":"final","text":"hi"}`)); ok {
		t.Fatal("message_user must never resolve into a client tool call")
	}
}

func TestNativeToolResolveNormalizesArguments(t *testing.T) {
	r := newNativeToolResolver(nativeTestSpecs())
	// Alias cmd -> command.
	call, ok := r.resolve("bash", json.RawMessage(`{"cmd":"ls -la","timeout":5}`))
	if !ok || call.Function.Name != "run_bash" {
		t.Fatalf("alias resolve = %+v ok=%v", call, ok)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args["command"] != "ls -la" || args["timeout"] != float64(5) {
		t.Fatalf("normalized args = %v", args)
	}
	// Bare string bound to the single required schema field.
	call, ok = r.resolve("run_bash", json.RawMessage(`"pwd"`))
	if !ok {
		t.Fatal("bare string for single-required tool should resolve")
	}
	_ = json.Unmarshal([]byte(call.Function.Arguments), &args)
	if args["command"] != "pwd" {
		t.Fatalf("bare string args = %v", args)
	}
	// Missing or blank required argument is refused instead of forwarded.
	if _, ok := r.resolve("run_bash", json.RawMessage(`{"timeout":3}`)); ok {
		t.Fatal("missing required command should not resolve")
	}
	if _, ok := r.resolve("run_bash", json.RawMessage(`{"command":"   "}`)); ok {
		t.Fatal("blank required command should not resolve")
	}
	if _, ok := r.resolve("get_weather", json.RawMessage(`{"city":null}`)); ok {
		t.Fatal("null required city should not resolve")
	}
}

func TestNativeToolEnvelopeParsesThroughToolGate(t *testing.T) {
	specs := nativeTestSpecs()
	r := newNativeToolResolver(specs)
	c1, ok := r.resolve("get_weather", json.RawMessage(`{"city":"柳州"}`))
	if !ok {
		t.Fatal("first call did not resolve")
	}
	c2, ok := r.resolve("bash", json.RawMessage(`{"cmd":"uptime"}`))
	if !ok {
		t.Fatal("second call did not resolve")
	}
	env := nativeCallsEnvelope([]openAIToolCall{c1, c2})
	// The envelope text itself must never leak to the user as content.
	var sink strings.Builder
	var calls []openAIToolCall
	g := newToolGate(specs, func(s string) error { sink.WriteString(s); return nil },
		func(c []openAIToolCall) error { calls = append(calls, c...); return nil }, nil)
	if err := g.Write(env); err != nil {
		t.Fatal(err)
	}
	if err := g.Finish(); err != nil {
		t.Fatal(err)
	}
	if sink.Len() != 0 {
		t.Fatalf("envelope leaked as content: %q", sink.String())
	}
	if len(calls) != 2 || calls[0].Function.Name != "get_weather" || calls[1].Function.Name != "run_bash" {
		t.Fatalf("gate calls = %+v", calls)
	}
	var cmdArgs map[string]string
	_ = json.Unmarshal([]byte(calls[1].Function.Arguments), &cmdArgs)
	if cmdArgs["command"] != "uptime" {
		t.Fatalf("normalized command did not reach gate: %s", calls[1].Function.Arguments)
	}
}

func TestNativeToolEarlyStreamCaptureDedupe(t *testing.T) {
	e := &earlyStream{}
	e.setNativeResolver(newNativeToolResolver(nativeTestSpecs()))
	if e.noteNativeToolCall("evt-1", "bash", json.RawMessage(`{"cmd":"date"}`)) == false {
		t.Fatal("first native call not captured")
	}
	// Same event reported again, or same call replayed with another event key,
	// must not duplicate the tool call.
	if e.noteNativeToolCall("evt-1", "bash", json.RawMessage(`{"cmd":"date"}`)) {
		t.Fatal("same event captured twice")
	}
	if e.noteNativeToolCall("evt-2", "run_bash", json.RawMessage(`{"command":"date"}`)) {
		t.Fatal("same call replayed under a second event key was duplicated")
	}
	if e.noteNativeToolCall("evt-3", "message_user", json.RawMessage(`{"state":"final","text":"hi"}`)) {
		t.Fatal("message_user must not be captured as a client tool call")
	}
	if e.noteNativeToolCall("evt-4", "unknown_tool", json.RawMessage(`{}`)) {
		t.Fatal("unknown tool must not be captured")
	}
	calls := e.NativeCalls()
	if len(calls) != 1 || calls[0].Function.Name != "run_bash" {
		t.Fatalf("captured calls = %+v", calls)
	}
	// Zero-value stream without a resolver stays inert.
	var bare earlyStream
	if bare.NativeCalls() != nil || bare.noteNativeToolCall("x", "bash", json.RawMessage(`{}`)) {
		t.Fatal("stream without resolver captured a call")
	}
}

func TestNativeDirectiveDisjointFromEnvelopeAndPlain(t *testing.T) {
	dir := nativeToolCatalogDirective(nativeTestSpecs(), "gen1")
	for _, want := range []string{"native tool-calling", "get_weather", "run_bash", "capy_tool_call", "message_user", "state \"final\""} {
		if !strings.Contains(dir, want) {
			t.Errorf("native directive missing %q:\n%s", want, dir)
		}
	}
	if strings.Contains(dir, plainTextInstruction) {
		t.Error("native directive should replace plainTextInstruction, not nest it")
	}
	if dir == toolCatalogDirective(nativeTestSpecs(), "gen1") {
		t.Error("native directive must differ from envelope directive")
	}
	env := toolCatalogDirective(nativeTestSpecs(), "gen1")
	if !strings.Contains(env, "message_user") {
		t.Error("envelope directive should also deliver via message_user final")
	}
}
