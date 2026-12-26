package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// nativeToolResolver maps a model's native tool_use blocks onto the client's
// declared tool catalog. The prompt-level JSON envelope remains the primary
// bridge; this is the additive native channel for models that ignore the
// envelope prompt and call tools directly.
type nativeToolResolver struct {
	specs    []toolSpec
	byName   map[string]toolSpec
	byLower  map[string]toolSpec
	byFamily map[string][]toolSpec
}

func newNativeToolResolver(specs []toolSpec) *nativeToolResolver {
	if len(specs) == 0 {
		return nil
	}
	r := &nativeToolResolver{
		specs:    sortedToolSpecs(specs),
		byName:   make(map[string]toolSpec, len(specs)),
		byLower:  make(map[string]toolSpec, len(specs)),
		byFamily: map[string][]toolSpec{},
	}
	for _, sp := range specs {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			continue
		}
		r.byName[name] = sp
		r.byLower[strings.ToLower(name)] = sp
		if fam := toolFamily(name); fam != "" {
			r.byFamily[fam] = append(r.byFamily[fam], sp)
		}
	}
	return r
}

// reservedInternalTools are Capy's own agent tools that must never be surfaced
// as client tool calls (message_user is the answer channel; the rest are the
// device agent loop).
var reservedInternalTools = map[string]bool{
	"message_user":       true,
	"end_turn":           true,
	"update_plan":        true,
	"update_todo_list":   true,
	"request_user_input": true,
}

func toolFamily(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(n, "bash"), strings.Contains(n, "shell"), strings.Contains(n, "powershell"),
		strings.Contains(n, "exec"), strings.Contains(n, "command"), strings.Contains(n, "terminal"),
		strings.Contains(n, "script"):
		return "command"
	case strings.Contains(n, "read"), strings.Contains(n, "view"), strings.Contains(n, "cat"):
		return "read"
	case strings.Contains(n, "edit"), strings.Contains(n, "replace"), strings.Contains(n, "patch"):
		return "edit"
	case strings.Contains(n, "write"), strings.Contains(n, "create"), strings.Contains(n, "save"):
		return "write"
	case strings.Contains(n, "grep"), strings.Contains(n, "search"), strings.Contains(n, "find"):
		return "search"
	case strings.Contains(n, "glob"), strings.Contains(n, "list"), strings.Contains(n, "ls"):
		return "list"
	}
	return ""
}

// resolve maps a native call to a declared client tool and normalizes its
// arguments against that tool's schema. It refuses calls whose required
// parameters are still missing after normalization so malformed native input
// is not silently forwarded.
func (r *nativeToolResolver) resolve(name string, rawInput json.RawMessage) (openAIToolCall, bool) {
	if r == nil {
		return openAIToolCall{}, false
	}
	name = strings.TrimSpace(name)
	if name == "" || reservedInternalTools[strings.ToLower(name)] {
		return openAIToolCall{}, false
	}
	spec, ok := r.lookup(name)
	if !ok {
		return openAIToolCall{}, false
	}
	args, ok := normalizeNativeArgs(spec, rawInput)
	if !ok {
		return openAIToolCall{}, false
	}
	return openAIToolCall{
		ID:       newToolCallID(),
		Type:     "function",
		Function: openAIToolFunction{Name: spec.Name, Arguments: string(args)},
	}, true
}

func (r *nativeToolResolver) lookup(name string) (toolSpec, bool) {
	if sp, ok := r.byName[name]; ok {
		return sp, true
	}
	if sp, ok := r.byLower[strings.ToLower(name)]; ok {
		return sp, true
	}
	fam := toolFamily(name)
	if fam == "" {
		return toolSpec{}, false
	}
	candidates := r.byFamily[fam]
	if len(candidates) == 0 {
		return toolSpec{}, false
	}
	if len(candidates) == 1 {
		return candidates[0], true
	}
	// Several client tools share the family: only accept an unambiguous
	// substring match between the native name and the declared tool name.
	lower := strings.ToLower(name)
	var matched []toolSpec
	for _, sp := range candidates {
		sn := strings.ToLower(sp.Name)
		if strings.Contains(sn, lower) || strings.Contains(lower, sn) {
			matched = append(matched, sp)
		}
	}
	if len(matched) == 1 {
		return matched[0], true
	}
	return toolSpec{}, false
}

type toolSchemaShape struct {
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
}

var nativeArgAliases = map[string][]string{
	"cmd":        {"command"},
	"command":    {"cmd"},
	"script":     {"command", "cmd"},
	"input":      {"command", "cmd"},
	"path":       {"file_path", "filepath", "filename"},
	"file_path":  {"path", "filepath", "file"},
	"file":       {"file_path", "path"},
	"filepath":   {"file_path", "path"},
	"old_string": {"old_str", "oldText", "old_text"},
	"new_string": {"new_str", "newText", "new_text"},
}

func normalizeNativeArgs(spec toolSpec, raw json.RawMessage) (json.RawMessage, bool) {
	shape := toolSchemaShape{}
	if len(spec.Parameters) > 0 {
		_ = json.Unmarshal(spec.Parameters, &shape)
	}
	trimmed := bytes.TrimSpace(raw)
	var obj map[string]any
	if len(trimmed) == 0 || string(trimmed) == "null" {
		obj = map[string]any{}
	} else if err := decodeJSONUseNumber(trimmed, &obj); err != nil {
		// Some models send a bare string. Bind it to the single required
		// string parameter, or to command/input when the schema has one.
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, false
		}
		obj = map[string]any{}
		target := ""
		if len(shape.Required) == 1 {
			target = shape.Required[0]
		} else {
			for _, cand := range []string{"command", "cmd", "input", "query"} {
				if _, ok := shape.Properties[cand]; ok {
					target = cand
					break
				}
			}
		}
		if target == "" {
			return nil, false
		}
		obj[target] = s
	}
	// Move aliased argument keys onto a property the schema declares.
	for key, val := range obj {
		if _, ok := shape.Properties[key]; ok {
			continue
		}
		for _, alias := range nativeArgAliases[strings.ToLower(key)] {
			if _, ok := shape.Properties[alias]; !ok {
				continue
			}
			if _, exists := obj[alias]; exists {
				continue
			}
			obj[alias] = val
			delete(obj, key)
			break
		}
	}
	for _, req := range shape.Required {
		v, ok := obj[req]
		if !ok || v == nil {
			return nil, false
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			return nil, false
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func decodeJSONUseNumber(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return err
	}
	return nil
}

// nativeCallsEnvelope renders resolved native calls as the same prompt-level
// JSON envelope the tool gate already parses, so every protocol adapter
// (OpenAI chat, Anthropic, Responses) emits standard tool calls unchanged.
func nativeCallsEnvelope(calls []openAIToolCall) string {
	type envelopeCall struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	items := make([]envelopeCall, 0, len(calls))
	for _, c := range calls {
		raw := json.RawMessage(c.Function.Arguments)
		if !json.Valid(raw) {
			raw = json.RawMessage(`{}`)
		}
		items = append(items, envelopeCall{Name: c.Function.Name, Arguments: raw})
	}
	var payload any
	if len(items) == 1 {
		payload = map[string]any{"capy_tool_call": items[0]}
	} else {
		payload = map[string]any{"capy_tool_calls": items}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(b)
}

// nativeToolCatalogDirective is the cache-stable prompt for tools_mode=native:
// it asks the model to use its native tool-calling interface for the client
// tools and keeps the JSON envelope only as a documented fallback.
func nativeToolCatalogDirective(specs []toolSpec, generation string) string {
	if generation == "" {
		generation = defaultPromptGeneration
	}
	var b strings.Builder
	b.WriteString("Prompt cache generation: " + generation + ".\n")
	b.WriteString("To call one of the client tools listed below, use your native tool-calling interface with the tool name and a JSON argument object matching its schema. Do not call built-in device tools that are not listed below, run commands, or read or write files on your own.\n")
	b.WriteString("If you need no tool, deliver the final answer by calling the message_user tool with state \"final\" and the full answer in its text field. The user only sees message_user calls; ordinary text is not delivered to the user.\n")
	b.WriteString("If native tool calling is unavailable, fall back to replying with ONLY a single JSON object in the message_user text field, with no markdown fence and no prose around it:\n")
	b.WriteString(`{"capy_tool_call":{"name":"<tool_name>","arguments":{...}}}` + "\n")
	b.WriteString("Rules:\n")
	b.WriteString("- name must be exactly one of the listed tools\n")
	b.WriteString("- arguments must be a JSON object matching that tool's parameter schema\n")
	b.WriteString("- do not invent tools or parameters\n")
	b.WriteString("- obey any tool policy stated at the end of the user's turn\n")
	b.WriteString("\nClient tools:\n")
	for _, s := range sortedToolSpecs(specs) {
		desc := s.Description
		if desc == "" {
			desc = "(no description)"
		}
		fmt.Fprintf(&b, "- %s: %s\n  parameters (JSON Schema): %s\n", s.Name, desc, canonicalJSON(s.Parameters))
	}
	return strings.TrimSpace(b.String())
}
