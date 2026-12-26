package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/pool"
	"capy2api/internal/publicapi"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

// chatRequest is the subset of the OpenAI chat completion request we consume.
type chatRequest struct {
	usage           turnUsage
	ReasoningEffort string        `json:"reasoning_effort"`
	Model           string        `json:"model"`
	Messages        []chatMessage `json:"messages"`
	Stream          bool          `json:"stream"`
	// Tools carries the caller's OpenAI tool definitions. The gateway bridges
	// them at the prompt level (see toolcall.go) and returns standard
	// tool_calls; if the array has no usable function definitions it is ignored.
	Tools json.RawMessage `json:"tools"`
	// ToolChoice is the OpenAI tool_choice policy (auto/none/required or a
	// named function).
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
	// ParallelToolCalls defaults to true; false asks for at most one call.
	ParallelToolCalls *bool `json:"parallel_tool_calls,omitempty"`
	// ToolsMode optionally overrides upstream.tools_mode for this request:
	// "envelope" (JSON envelope prompt) or "native" (native tool-calling prompt).
	ToolsMode string `json:"tools_mode,omitempty"`
	// ClientTools is an accepted alias for ToolsMode so agent clients can opt
	// into the native channel without a separate config change.
	ClientTools string `json:"client_tools,omitempty"`
	// StreamOptions is accepted for OpenAI streaming compatibility. When the
	// caller asks for include_usage we emit the trailing usage chunk before [DONE].
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
	// Resolved once in handleChat; unexported so clients cannot inject them.
	catalog         []toolSpec
	catalogReady    bool
	suggestion      bool
	cachedDirective string
	toolSpecs       []toolSpec
	toolPolicy      toolPolicy
	// User is the OpenAI end-user hint. It namespaces automatic conversations;
	// it is not trusted as a sole conversation id because many clients send the
	// same end-user value across unrelated chats.
	User string `json:"user,omitempty"`
	// Explicit conversation/session hints used by common agent clients. They
	// take precedence over content-based conversation detection.
	ConversationID string `json:"conversation_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
	// Responses API continuation fields (unexported so Chat clients cannot
	// inject them). previousResponseID is resolved once in handleResponses to
	// continuationKey, the sticky session key of the referenced response.
	previousResponseID string
	continuationKey    string
	// Resolved once in prepareChat.
	turnMedia         []resolvedMedia
	mediaCache        map[string][]uploadedTurnFile
	historyMedia      []resolvedMedia
	historyMediaReady bool
	// streamingResponse is set by runStreamChat so the final usage backfill does
	// not block the SSE terminal frame; the async cache collector handles it.
	streamingResponse bool
	// wantStreamUsage asks for a bounded synchronous usage backfill before the
	// terminal streaming frame (OpenAI include_usage, Anthropic message_delta,
	// Responses response.completed).
	wantStreamUsage bool
}

// streamOptions are the subset of OpenAI stream_options we understand.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// sessionSelection is the resolved sticky-session key for one request.
type sessionSelection struct {
	Key     string
	BaseKey string // non-empty for content-anchored automatic conversations
	Source  string // header:<name>, body:<field>, user, default, or auto
}

// sessionResolution carries everything the chat path needs to keep one
// conversation on one jam and to give a new conversation its own jam.
type sessionResolution struct {
	Selection sessionSelection
	Footprint autoFingerprint
	InstrSig  string // directive / tool-bridge mode hash
	SystemSig string // system+developer prompt hash (observability)
}

type sessionCtxKey struct{}

func sessionFrom(ctx context.Context) *sessionResolution {
	r, _ := ctx.Value(sessionCtxKey{}).(*sessionResolution)
	return r
}

type messageToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatMessage struct {
	Role       string            `json:"role"`
	Content    json.RawMessage   `json:"content"`
	Name       string            `json:"name,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
	ToolCalls  []messageToolCall `json:"tool_calls,omitempty"`
	// Images and Files are attachment references parsed by protocol adapters.
	// Raw OpenAI-style content parts are parsed by parseOpenAIContentParts when
	// the message is processed.
	Images []chatImage `json:"-"`
	Files  []chatImage `json:"-"`
}

// textContent flattens an OpenAI message content (string or parts array).
func textContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			sb.WriteString(p.Text)
		}
		return sb.String()
	}
	return ""
}

// lastUserText returns the most recent user message text.
func lastUserText(msgs []chatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return textContent(msgs[i].Content)
		}
	}
	return ""
}

// maxPromptChars bounds what we forward upstream.
//
// An agent client sends a long system prompt plus its whole conversation on
// every turn. Capy's jam API takes one message, so all of it has to be folded
// into a single string; without a cap a long session would eventually exceed
// whatever the upstream accepts and fail in a way that looks like a model
// problem. The tail is what matters, so the head is dropped.
const maxPromptChars = 120000

// plainTextInstruction is prepended when Upstream.PlainTextDirective is on.
//
// Capy's models act as agents on the device. The delivery path is the
// message_user tool: plain assistant prose is rejected by Capy's
// delivery_reminder and retried in a second model turn, which measured 9-10s
// of extra latency and a second "final reply not delivered" round. Asking for
// the answer through message_user directly produces a single turn: measured on
// 162, particle 14.4s -> 4.9s and deepseek/glm 5-8s end to end.
const plainTextInstruction = "Deliver your final answer by calling the message_user tool with state \"final\" " +
	"and the full answer in its text field. The user only sees message_user calls; ordinary text is not " +
	"delivered to the user. Do not call any other tools, run commands, or read or write files. " +
	"If you need more information, ask for it in message_user instead of fetching it."

// directiveFor returns the instruction to prepend for this request. Requests
// carrying client tools get the tool-bridge directive instead of the plain
// text-only one, since the bridge needs the JSON envelope contract.
func (req *chatRequest) allTools() []toolSpec {
	if req.catalogReady {
		return req.catalog
	}
	return parseToolSpecs(req.Tools)
}

func (s *Server) directiveFor(req *chatRequest) string {
	if req.cachedDirective != "" {
		return req.cachedDirective
	}
	// The directive must stay identical for the whole conversation even when
	// the caller flips tool_choice or parallel_tool_calls per turn. Use the
	// full parsed tool catalog (not the policy-filtered req.toolSpecs) and a
	// stable generation tag; per-turn policy is carried by turnConstraint.
	specs := req.allTools()
	if len(specs) == 0 && len(req.toolSpecs) > 0 {
		// Direct unit-test callers may populate toolSpecs without raw Tools.
		specs = req.toolSpecs
	}
	if len(specs) > 0 {
		if req.nativeToolsMode(s.cfg) {
			return nativeToolCatalogDirective(specs, s.promptGeneration())
		}
		return toolCatalogDirective(specs, s.promptGeneration())
	}
	return s.directive()
}

// nativeToolsMode reports whether this request should ask the model to call
// client tools natively instead of writing the JSON envelope. Request fields
// override the server-level upstream.tools_mode setting.
func (req *chatRequest) nativeToolsMode(cfg *config.Config) bool {
	if req == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(req.ToolsMode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(req.ClientTools))
	}
	if mode == "" && cfg != nil {
		mode = strings.ToLower(strings.TrimSpace(cfg.Upstream.ToolsMode))
	}
	return mode == "native"
}

// turnConstraint returns the per-turn tool_choice/parallel constraint that is
// appended to the latest user turn rather than the cacheable directive.
func (s *Server) turnConstraint(req *chatRequest) string {
	if len(req.allTools()) == 0 && len(req.toolSpecs) == 0 {
		return ""
	}
	policy := req.toolPolicy
	if policy.Mode == "" {
		p, err := parseToolPolicy(req.ToolChoice, req.ParallelToolCalls)
		if err != nil {
			return ""
		}
		policy = p
	}
	return toolTurnPolicyConstraint(policy)
}

func (s *Server) systemChangeAction() string {
	switch strings.ToLower(strings.TrimSpace(s.cfg.Upstream.SystemChangeAction)) {
	case "append", "ignore":
		return strings.ToLower(strings.TrimSpace(s.cfg.Upstream.SystemChangeAction))
	default:
		return "rebuild"
	}
}

// directive returns the instruction to prepend, or "" when disabled.
func (s *Server) directive() string {
	if s.cfg.Upstream.PlainTextDirective {
		return plainTextInstruction
	}
	return ""
}

// systemText joins every system message, which is where an agent client puts
// its instructions.
//
// These used to be dropped entirely: only the last user message reached Capy,
// so the model never saw the rules it was being asked to follow and answered
// as a general assistant. That is the difference between "the model ignored my
// instructions" and "the instructions were never sent".
func systemText(msgs []chatMessage) string {
	var parts []string
	for _, m := range msgs {
		if m.Role != "system" && m.Role != "developer" {
			continue
		}
		if s := strings.TrimSpace(textContent(m.Content)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// transcriptFor renders the whole conversation into the single message a fresh
// Capy thread starts from, using the default character budget.
func transcriptFor(msgs []chatMessage, directive string) string {
	return transcriptForLimit(msgs, directive, maxPromptChars)
}

// transcriptBlock renders one message as a labelled paragraph. System and
// developer messages return kind="system" so the transcript builder can pin
// them at the head instead of truncating them with old history.
func transcriptBlock(m chatMessage) (kind, text string) {
	body := strings.TrimSpace(textContent(m.Content))
	if m.Role == "assistant" && len(m.ToolCalls) > 0 {
		var b strings.Builder
		if body != "" {
			b.WriteString("Assistant: ")
			b.WriteString(body)
			b.WriteString("\n\n")
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "Assistant called tool %s(%s)\n\n", tc.Function.Name, tc.Function.Arguments)
		}
		return "history", strings.TrimSpace(b.String())
	}
	if body == "" {
		if atts := messageAttachments(m); len(atts) > 0 {
			body = attachmentSummary(atts)
		}
	}
	if body == "" {
		return "", ""
	}
	var label string
	switch m.Role {
	case "system", "developer":
		return "system", "System: " + body
	case "assistant":
		label = "Assistant: "
	case "user":
		label = "User: "
	case "tool":
		label = "Tool result"
		if m.Name != "" {
			label += " (" + m.Name + ")"
		}
		if m.ToolCallID != "" {
			label += " [" + m.ToolCallID + "]"
		}
		label += ": "
	default:
		label = m.Role + ": "
	}
	return "history", label + body
}

// transcriptForLimit builds a fresh-thread prompt. System instructions and the
// directive are pinned; if the whole history does not fit, the oldest
// conversation blocks are dropped first. The previous implementation kept the
// tail of everything, which silently discarded the agent's system prompt when a
// large prompt exceeded the cap.
func transcriptForLimit(msgs []chatMessage, directive string, limit int) string {
	text, _ := checkedTranscript(msgs, directive, limit)
	return text
}

type promptOverflow int

func (p promptOverflow) Error() string {
	return fmt.Sprintf("mandatory instructions and latest input exceed upstream.max_prompt_chars (%d bytes); shorten input or tools", int(p))
}
func (promptOverflow) AccountNeutral() bool { return true }

// Keep pinned instructions and the latest input intact. Only complete older
// blocks may be discarded; parallel tool results must stay together.
func checkedTranscript(msgs []chatMessage, directive string, limit int) (string, error) {
	if limit <= 0 {
		limit = maxPromptChars
	}
	var pinned, history []string
	if d := strings.TrimSpace(directive); d != "" {
		pinned = append(pinned, d)
	}
	required := 0
	for _, m := range msgs {
		kind, block := transcriptBlock(m)
		if block == "" {
			continue
		}
		if kind == "system" {
			pinned = append(pinned, block)
			continue
		}
		if m.Role == "user" || m.Role == "assistant" {
			required = len(history)
		}
		history = append(history, block)
	}
	head := strings.Join(pinned, "\n\n")
	if len(head) > limit {
		return "", promptOverflow(limit)
	}
	if len(history) == 0 {
		return head, nil
	}
	if head != "" {
		head += "\n\n"
	}
	budget := limit - len(head)
	idx := len(history)
	for idx > 0 {
		n := len(history[idx-1])
		if idx < len(history) {
			n += 2
		}
		if n > budget {
			break
		}
		idx--
		budget -= n
	}
	if idx > required || idx == len(history) {
		return "", promptOverflow(limit)
	}
	const marker = "…(earlier conversation history truncated)\n\n"
	if idx > 0 {
		for budget < len(marker) && idx < required {
			budget += len(history[idx]) + 2
			idx++
		}
		if budget >= len(marker) {
			head += marker
		}
	}
	return head + strings.Join(history[idx:], "\n\n"), nil
}

// tailRunes returns at most max bytes from the tail of s without splitting a
// UTF-8 rune.
func tailRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := len(s) - max
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return s[cut:]
}

// trailingToolResults renders tool-result messages that follow the last user
// message. During a standard OpenAI tool loop the client sends no new user
// message, so without this a warm thread would be asked the original question
// again instead of receiving the tool output.
func trailingToolResults(msgs []chatMessage) string {
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			lastUser = i
			break
		}
	}
	var parts []string
	for i := lastUser + 1; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role != "tool" {
			continue
		}
		body := strings.TrimSpace(textContent(m.Content))
		if body == "" {
			if atts := messageAttachments(m); len(atts) > 0 {
				body = attachmentSummary(atts)
			}
		}
		if body == "" {
			continue
		}
		label := strings.TrimSpace(m.Name)
		if label == "" {
			label = strings.TrimSpace(m.ToolCallID)
		}
		if label == "" {
			label = "tool"
		}
		parts = append(parts, fmt.Sprintf("Tool result (%s):\n%s", label, body))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n") + "\n\nContinue the task: call another tool with the JSON envelope if needed, or give the final answer in plain text."
}

// latestTurn renders only the newest input for a warm thread.
//
// The jam already owns the system prompt, directive and earlier turns from its
// first message. Re-sending them every turn duplicated thousands of tokens,
// invalidated prompt-cache benefits, and let an old directive conflict with a
// new one. A change in directive (plain-text vs tool-bridge) starts a fresh jam
// instead of appending a second, contradictory instruction.
func latestTurn(msgs []chatMessage) string { return clampPrompt(latestInput(msgs)) }
func latestInput(msgs []chatMessage) string {
	last := strings.TrimSpace(lastUserText(msgs))
	if toolResult := trailingToolResults(msgs); toolResult != "" {
		last = toolResult
	}
	if last == "" {
		last = imageOnlyPrompt(msgs)
	}
	return last
}

// clampPrompt keeps the tail of an over-long prompt using the default budget.
func clampPrompt(s string) string {
	return clampPromptTo(s, maxPromptChars)
}

func clampPromptTo(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	const marker = "…(earlier context truncated)\n\n"
	keep := limit - len(marker)
	if keep <= 0 {
		return tailRunes(s, limit)
	}
	return marker + tailRunes(s, keep)
}

// handleChat is the main translation path.
const defaultMaxBodyMB = 32

func (s *Server) maxBodyMB() int {
	mb := 0
	if s != nil && s.cfg != nil {
		mb = s.cfg.Server.MaxBodyMB
	}
	if mb <= 0 {
		mb = defaultMaxBodyMB
	}
	return mb
}

// readChatBody enforces the configured body limit explicitly. The old
// io.LimitReader silently truncated oversized requests, which surfaced as a
// misleading JSON parse error instead of a clear 413.
func readChatBody(w http.ResponseWriter, r *http.Request, limit int64) (body []byte, tooLarge bool, err error) {
	if limit <= 0 {
		limit = defaultMaxBodyMB << 20
	}
	if r.ContentLength > limit {
		return nil, true, nil
	}
	body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return body, false, nil
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	tr := traceFrom(r.Context())
	if !s.authorize(r) {
		if tr != nil {
			tr.setError("invalid_api_key")
		}
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	body, tooLarge, err := readChatBody(w, r, int64(s.maxBodyMB())<<20)
	if tooLarge {
		if tr != nil {
			tr.setError("request_too_large")
		}
		writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit (server.max_body_mb)", s.maxBodyMB()))
		return
	}
	if err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	model, key, res, aerr := s.prepareChat(r, &req)
	if aerr != nil {
		writeErr(w, aerr.Status, aerr.Code, aerr.Message)
		return
	}
	r, cancel := s.bindChatContext(r, res)
	defer cancel()
	if req.Stream {
		s.streamChat(w, r, &req, model, key)
		return
	}
	s.blockingChat(w, r, &req, model, key)
}

var explicitSessionHeaders = []struct {
	name   string
	source string
}{
	{"X-Capy-Session", "header:x-capy-session"},
	{"X-Session-ID", "header:x-session-id"},
	{"X-Session-Affinity", "header:x-session-affinity"},
	{"Session-ID", "header:session-id"},
	{"Session_ID", "header:session_id"},
	{"X-Conversation-ID", "header:x-conversation-id"},
	{"Conversation-ID", "header:conversation-id"},
	{"X-Claude-Code-Session-ID", "header:x-claude-code-session-id"},
	{"X-OpenCode-Session", "header:x-opencode-session"},
	{"X-Multi-Turn-Session-Id", "header:x-multi-turn-session-id"},
	{"X-LiteLLM-Session-Id", "header:x-litellm-session-id"},
	{"X-TFY-Conversation-ID", "header:x-tfy-conversation-id"},
}

func headerValueCI(r *http.Request, name string) string {
	for k, vals := range r.Header {
		if strings.EqualFold(k, name) {
			for _, v := range vals {
				if s := strings.TrimSpace(v); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func sessionKeyScope(r *http.Request) string {
	scope := "default"
	if id := identityFrom(r.Context()); id != nil {
		if strings.TrimSpace(id.scope) != "" {
			return id.scope
		}
		if strings.TrimSpace(id.name) != "" {
			// Defensive fallback for identities constructed outside authenticate
			// (tests); real named keys always carry a secret-derived scope.
			scope = strings.TrimSpace(id.name)
		}
	}
	return scope
}

// clientFingerprint identifies the calling client program and wire protocol.
// DSH and Codex both send session-id headers (Dash and Underscore variants are
// normalized to the same header name by HTTP servers), and both can target the
// same gateway API key. Scoping only by header value lets a fixed/reused id,
// or an auto-detected conversation whose opening prompt and first reply match,
// attach one tool to the other tool's Capy jam. User-Agent, Originator and the
// request path are stable for a client across turns of one conversation while
// separating different tools at the same gateway.
func clientFingerprint(r *http.Request) string {
	if r == nil {
		return digestParts("client", "", "", "")
	}
	ua := strings.ToLower(strings.TrimSpace(headerValueCI(r, "User-Agent")))
	origin := strings.ToLower(strings.TrimSpace(headerValueCI(r, "Originator")))
	path := strings.ToLower(strings.TrimSpace(r.URL.Path))
	return digestParts("client", path, origin, ua)
}

// sessionNamespace builds the per-API-key scope used for every sticky session
// key. It includes the calling client fingerprint so two clients sharing one
// API key can never collide on the same explicit session id or automatic
// conversation slot.
func sessionNamespace(r *http.Request) string {
	return sessionKeyScope(r) + "|c:" + clientFingerprint(r)
}

func normalizeSessionHint(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 200 {
		return "h:" + digestParts("session", v)
	}
	return v
}

// resolveSession decides which Capy thread a request belongs to.
//
// Priority:
//  1. explicit continuation (previous_response_id);
//  2. background suggestion requests without continuation: always a fresh side
//     branch so they never advance the foreground conversation;
//  3. explicit conversation/session headers used by agent clients;
//  4. explicit body fields conversation_id, session_id, prompt_cache_key;
//  5. legacy pool.default_session, ONLY when pool.force_default_session=true;
//  6. automatic conversation detection from message lineage.
//
// Every key is scoped by API-key name and client fingerprint, so different
// clients — or different keys — can never share a jam even when both send the
// same session header.
func (s *Server) resolveSession(r *http.Request, req *chatRequest) *sessionResolution {
	namespace := sessionNamespace(r)
	if key := strings.TrimSpace(req.continuationKey); key != "" {
		return s.finishSessionResolution(r, req, sessionSelection{
			Key:    key,
			Source: "previous_response_id",
		})
	}
	if req.suggestion {
		// Without an explicit continuation, a suggestion is a side branch.
		return s.finishSessionResolution(r, req, sessionSelection{
			Key:    "k:" + namespace + "|suggestion:" + upstream.NewJamID(),
			Source: "suggestion",
		})
	}
	for _, h := range explicitSessionHeaders {
		if v := headerValueCI(r, h.name); v != "" {
			v = normalizeSessionHint(v)
			sel := sessionSelection{
				Key:    "k:" + namespace + "|sid:" + h.source + "=" + v,
				Source: h.source,
			}
			return s.finishSessionResolution(r, req, sel)
		}
	}
	for _, f := range []struct{ field, value string }{
		{"conversation_id", req.ConversationID},
		{"session_id", req.SessionID},
		{"prompt_cache_key", req.PromptCacheKey},
	} {
		if v := strings.TrimSpace(f.value); v != "" {
			v = normalizeSessionHint(v)
			sel := sessionSelection{
				Key:    "k:" + namespace + "|sid:body." + f.field + "=" + v,
				Source: "body:" + f.field,
			}
			return s.finishSessionResolution(r, req, sel)
		}
	}
	if s.cfg.Pool.ForceDefaultSession {
		if def := strings.TrimSpace(s.cfg.Pool.DefaultSession); def != "" {
			sel := sessionSelection{
				Key:    "k:" + namespace + "|sid:default=" + def,
				Source: "default",
			}
			return s.finishSessionResolution(r, req, sel)
		}
	}

	fp := footprintFor(req.Messages)
	instrSig, systemSig := s.sessionSignatures(req)
	fp.Model = strings.TrimSpace(req.Model)
	fp.SystemSig = systemSig
	fp.InstrSig = instrSig
	base := autoBaseKey(namespace, req)
	key := s.sess.resolveAuto(base, fp)
	sel := sessionSelection{
		Key:     key,
		BaseKey: base,
		Source:  "auto",
	}
	return &sessionResolution{
		Selection: sel,
		Footprint: fp,
		InstrSig:  instrSig,
		SystemSig: systemSig,
	}
}

func (s *Server) finishSessionResolution(r *http.Request, req *chatRequest, sel sessionSelection) *sessionResolution {
	return s.finishSessionResolutionWithFootprint(req, sel, footprintFor(req.Messages))
}

func (s *Server) sessionSignatures(req *chatRequest) (instrSig, systemSig string) {
	directive := s.directiveFor(req)
	return digestParts("directive", s.promptGeneration(), directive), digestParts("system", systemText(req.Messages))
}

func (s *Server) finishSessionResolutionWithFootprint(req *chatRequest, sel sessionSelection, fp autoFingerprint) *sessionResolution {
	instrSig, systemSig := s.sessionSignatures(req)
	fp.Model = strings.TrimSpace(req.Model)
	fp.SystemSig = systemSig
	fp.InstrSig = instrSig
	return &sessionResolution{
		Selection: sel,
		Footprint: fp,
		InstrSig:  instrSig,
		SystemSig: systemSig,
	}
}

// cacheAffinityKeyFor fingerprints the cacheable prefix of a new conversation:
// model + system/developer prompt + tool-bridge/plain directive. Two chats with
// the same prefix are routed toward the account that recently warmed it.
func cacheAffinityKeyFor(model string, res *sessionResolution) string {
	if res == nil {
		return ""
	}
	return digestParts("affinity", strings.TrimSpace(model), res.SystemSig, res.InstrSig)
}

func autoBaseKey(scope string, req *chatRequest) string {
	anchor := promptKey(req.Messages)
	if anchor == "" {
		anchor = "auto:empty"
	}
	// The OpenAI `user` field is a namespace, not a conversation id: many
	// clients keep it constant for an entire account. Combining it with the
	// first real user message keeps one user's chats isolated while a new chat
	// still gets a new anchor.
	base := "k:" + scope
	if u := strings.TrimSpace(req.User); u != "" {
		base += "|u:" + digestParts("user", u)
	}
	if m := strings.TrimSpace(req.Model); m != "" {
		base += "|m:" + digestParts("model", m)
	}
	return base + "|" + anchor
}

// promptKey derives a stable conversation anchor from the earliest non-empty
// user message. Lineage disambiguation in sessionStore handles two separate
// chats that happen to begin with the same text.
func promptKey(msgs []chatMessage) string {
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		t := textContent(m.Content)
		img := imageDigestForMessage(m)
		if strings.TrimSpace(t) == "" && img == "" {
			continue
		}
		sum := sha256.Sum256([]byte(t + "|" + img))
		return "auto:" + fmt.Sprintf("%x", sum[:12])
	}
	return ""
}

func digestParts(parts ...string) string {
	h := sha256.New()
	var n [8]byte
	for _, p := range parts {
		binary.LittleEndian.PutUint64(n[:], uint64(len(p)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(p))
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:12])
}

// canonicalArgs normalizes JSON argument text so a client that re-serializes
// tool arguments (different whitespace or key order) still matches the reply
// digest recorded when the tool_calls were emitted.
func canonicalArgs(args string) string {
	s := strings.TrimSpace(args)
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

func toolCallsDigest(calls []messageToolCall) string {
	parts := make([]string, 0, len(calls)*2)
	for _, tc := range calls {
		parts = append(parts, tc.Function.Name, canonicalArgs(tc.Function.Arguments))
	}
	return digestParts(parts...)
}

func emittedToolCallsDigest(calls []openAIToolCall) string {
	parts := make([]string, 0, len(calls)*2)
	for _, tc := range calls {
		parts = append(parts, tc.Function.Name, canonicalArgs(tc.Function.Arguments))
	}
	return digestParts(parts...)
}

func assistantMessageDigest(m chatMessage) string {
	text := strings.TrimSpace(textContent(m.Content))
	if len(m.ToolCalls) > 0 {
		return digestParts("assistant-tools", text, toolCallsDigest(m.ToolCalls))
	}
	return digestParts("assistant-text", text)
}

func requestDigest(msgs []chatMessage) string {
	parts := make([]string, 0, len(msgs)*4)
	for _, m := range msgs {
		parts = append(parts, m.Role, strings.TrimSpace(m.Name), strings.TrimSpace(m.ToolCallID), strings.TrimSpace(textContent(m.Content)))
		parts = append(parts, imageDigestForMessage(m))
		if len(m.ToolCalls) > 0 {
			parts = append(parts, toolCallsDigest(m.ToolCalls))
		} else {
			parts = append(parts, "")
		}
	}
	return digestParts(parts...)
}

func footprintFor(msgs []chatMessage) autoFingerprint {
	fp := autoFingerprint{RequestSig: requestDigest(msgs)}
	for _, m := range msgs {
		if m.Role == "user" {
			fp.UserCount++
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "assistant" {
			continue
		}
		if strings.TrimSpace(textContent(m.Content)) == "" && len(m.ToolCalls) == 0 {
			continue
		}
		fp.HasAssistant = true
		fp.LastAssistantSig = assistantMessageDigest(m)
		// Fingerprint the entire history through the last assistant turn, not
		// just that one reply. Two conversations with the same opening prompt
		// frequently receive the same terse first reply (e.g. an identical
		// tool call), and matching only the last reply would merge them.
		fp.HistorySig = requestDigest(msgs[:i+1])
		break
	}
	return fp
}

// nextHistorySig predicts the history fingerprint of the client's next turn:
// the current request messages followed by the assistant message this gateway
// just returned. It must use the same canonical conversion as footprintFor so
// a continuing conversation matches its own slot while a different transcript
// with an identical last reply does not.
func nextHistorySig(msgs []chatMessage, replyText string, calls []openAIToolCall) string {
	reply := chatMessage{Role: "assistant", Content: jsonString(replyText)}
	if len(calls) > 0 {
		reply.ToolCalls = make([]messageToolCall, 0, len(calls))
		for _, c := range calls {
			var tc messageToolCall
			tc.ID = c.ID
			tc.Type = "function"
			tc.Function.Name = c.Function.Name
			tc.Function.Arguments = c.Function.Arguments
			reply.ToolCalls = append(reply.ToolCalls, tc)
		}
	}
	extended := make([]chatMessage, 0, len(msgs)+1)
	extended = append(extended, msgs...)
	extended = append(extended, reply)
	return requestDigest(extended)
}

func replyDigest(text string, calls []openAIToolCall) string {
	if len(calls) > 0 {
		return digestParts("assistant-tools", strings.TrimSpace(text), emittedToolCallsDigest(calls))
	}
	return digestParts("assistant-text", strings.TrimSpace(text))
}

// threadTitle gives every new Capy jam a short, human-readable title derived
// from the opening user message so new agent chats are distinguishable in the
// Capy thread list instead of all sharing one thread.
func threadTitle(msgs []chatMessage) string {
	var first string
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		if t := strings.TrimSpace(textContent(m.Content)); t != "" {
			first = t
			break
		}
	}
	if first == "" {
		return "Agent chat"
	}
	fields := strings.Fields(first)
	title := strings.Join(fields, " ")
	runes := []rune(title)
	const maxTitleRunes = 60
	if len(runes) > maxTitleRunes {
		title = string(runes[:maxTitleRunes]) + "…"
	}
	return title
}

// hasTools reports whether the request asked for tool calling.
func hasTools(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "[]"
}

// latestEventID returns the newest event ID in a jam, used to seed a cursor
// for a session that predates cursor tracking. Errors yield an empty cursor:
// the worst case is the old replay behavior, not a failed request.
func (s *Server) latestEventID(ctx context.Context, jwt, org, jamID string) string {
	events, err := s.client.ListEvents(ctx, jwt, org, jamID, 20)
	if err != nil {
		return ""
	}
	latest := ""
	for _, ev := range events {
		if ev.ID > latest {
			latest = ev.ID
		}
	}
	return latest
}

// sendTurnMessage posts a user turn into an existing jam. SendVia selects the
// transport: app (desktop API), public (org API key), or auto (public when a
// key exists with safe fallback on definite HTTP rejections).
func (s *Server) sendTurnMessage(ctx context.Context, acc *store.Account, jwt, org, jamID, msg, model string, files []uploadedTurnFile) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(s.cfg.Upstream.SendVia))
	if mode == "" {
		mode = "app"
	}
	if acc != nil && acc.APIKey != "" && (mode == "public" || mode == "auto") {
		reasoning := upstream.TurnMode(ctx, s.cfg.Upstream.ReasoningMode)
		req := publicapi.SendMessageRequest{
			Text:     msg,
			Files:    publicFiles(files),
			Delivery: "queue",
		}
		if model != "" {
			req.Model = &publicapi.ModelSelection{ModelID: model, ReasoningMode: reasoning}
		}
		err := s.publicClient(acc.APIKey).SendMessage(ctx, jamID, req)
		if err == nil {
			return "", nil
		}
		if mode == "public" {
			return "", err
		}
		// Only fall back when Capy definitely rejected the request before
		// accepting it; a timeout could mean the message was already queued.
		var se *publicapi.StatusError
		if !errors.As(err, &se) || !publicSendFallbackStatus(se.Status) {
			return "", err
		}
		log.Printf("chat: public SendMessage rejected HTTP %d; falling back to app send", se.Status)
	}
	return s.client.SendMessage(ctx, jwt, org, jamID, msg, model, upstream.DeliveryQueue, upstreamFiles(files)...)
}

func publicFiles(files []uploadedTurnFile) []publicapi.MessageFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]publicapi.MessageFile, 0, len(files))
	for _, f := range files {
		out = append(out, publicapi.MessageFile{FileID: f.FileID, Name: f.Name})
	}
	return out
}

func upstreamFiles(files []uploadedTurnFile) []upstream.MessageFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]upstream.MessageFile, 0, len(files))
	for _, f := range files {
		out = append(out, upstream.MessageFile{
			FileID: f.FileID, Name: f.Name, MediaType: f.MediaType, SizeBytes: f.SizeBytes,
		})
	}
	return out
}

func publicSendFallbackStatus(code int) bool {
	switch code {
	case 401, 403, 404, 405, 429:
		return true
	}
	return false
}

// runExchange delivers the prompt to Capy and forwards assistant text.
//
// The prompt is built here rather than by the caller because what to send
// depends on whether this reuses an existing Capy thread: a new thread has no
// memory of its own, so it needs the whole conversation; a reused one already
// has the earlier turns.
//
// Flow:
//  1. resolve a session JWT (Clerk cookie+Origin exchange)
//  2. reuse the sticky jam when we have one, otherwise create a new jam whose
//     first message is the prompt
//  3. poll the jam's events, emitting assistant text as it appears
//
// Why polling rather than the NDJSON stream: for a freshly created jam the
// stream opens, replays an empty page and immediately sends an "end" frame.
// Treating that as "turn finished" returns an empty answer in ~4s while the
// agent is still starting. The desktop client polls events too, so this
// matches reality. Polling also survives proxy chains that break long-lived
// connections.
//
// Completion is decided by three signals, in order:
//   - a message_user block with state=final  -> that is the answer
//   - jam status becomes idle after the agent has produced events
//   - jam status becomes failed  -> surface the error
func (s *Server) runExchange(ctx context.Context, l *pool.Lease, key string, req *chatRequest, model, overridePrompt string, emit func(text string) error, emitReasoning func(string) error) (retErr error) {
	if req != nil {
		ctx = upstream.WithEffort(ctx, model, req.ReasoningEffort)
	}
	acc := l.Acc
	jwt, err := s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		return err
	}
	org := acc.DefaultOrg()
	if org == "" {
		return errors.New("account has no org")
	}
	var files []uploadedTurnFile
	uploadMediaCached := func(variant string, media []resolvedMedia) ([]uploadedTurnFile, error) {
		if len(media) == 0 {
			return nil, nil
		}
		cacheKey := acc.UID + "|" + acc.APIKey + "|" + variant
		if req.mediaCache != nil {
			if cached := req.mediaCache[cacheKey]; len(cached) > 0 {
				return cached, nil
			}
		}
		uploaded, uerr := s.uploadTurnMedia(ctx, acc.APIKey, media)
		if uerr != nil {
			return nil, uerr
		}
		if req.mediaCache == nil {
			req.mediaCache = map[string][]uploadedTurnFile{}
		}
		req.mediaCache[cacheKey] = uploaded
		return uploaded, nil
	}

	start := time.Now()
	directive := s.directiveFor(req)
	turnConstraint := s.turnConstraint(req)
	var firstEmitNanos, firstReasonNanos atomic.Int64
	origEmit := emit
	emit = func(text string) error {
		if firstEmitNanos.Load() == 0 {
			firstEmitNanos.CompareAndSwap(0, int64(time.Since(start)))
		}
		return origEmit(text)
	}
	if emitReasoning != nil {
		origReasoning := emitReasoning
		emitReasoning = func(text string) error {
			if firstReasonNanos.Load() == 0 {
				firstReasonNanos.CompareAndSwap(0, int64(time.Since(start)))
			}
			return origReasoning(text)
		}
	}
	early := newEarlyStream(emit, emitReasoning)
	early.terminalOnly = s.realtimeTerminalOnly(model)
	if tr := traceFrom(ctx); tr != nil {
		early.reqID = tr.getRequestID()
	}
	early.onDivergence = func(string) { s.streamDivergences.Add(1) }
	if req != nil {
		specs := req.toolSpecs
		if len(specs) == 0 {
			specs = req.allTools()
		}
		early.setNativeResolver(newNativeToolResolver(specs))
	}
	emit = early.emitAuthoritative
	res := sessionFrom(ctx)
	affinityKey := ""
	if s.cfg.Pool.CacheAffinity && req != nil {
		affinityKey = cacheAffinityKeyFor(model, res)
	}
	instrSig, systemSig := "", ""
	if res != nil {
		instrSig, systemSig = res.InstrSig, res.SystemSig
	}
	var rtCancel context.CancelFunc
	var jamCh chan string
	var rtReady chan bool
	if s.cfg.Realtime.Enabled {
		var rtCtx context.Context
		rtCtx, rtCancel = context.WithCancel(ctx)
		jamCh = make(chan string, 1)
		rtReady = make(chan bool, 1)
		go s.runRealtimeEarly(rtCtx, acc, jwt, jamCh, early, rtReady)
	}
	defer func() {
		if rtCancel != nil {
			rtCancel()
		}
		// Surface native client tool calls through the same tool gate the JSON
		// envelope uses, so every protocol emits standard tool_calls. This runs
		// before finish() (which closes the sink) and before gate.Finish().
		if retErr == nil {
			if calls := early.NativeCalls(); len(calls) > 0 {
				if env := nativeCallsEnvelope(calls); env != "" {
					if err := early.deliverEnvelope(env); err != nil {
						retErr = err
					}
				}
			}
		}
		early.finish()
		if retErr == nil {
			retErr = early.Err()
		}
	}()
	announceJam := func(id string) {
		if jamCh != nil && id != "" {
			select {
			case jamCh <- id:
			default:
			}
		}
	}
	// Check whether the realtime subscription is ready before posting. With
	// subscribe_wait=0 this is a non-blocking check so normal requests pay no
	// extra latency; operators can raise it to trade a little setup time for a
	// stronger guarantee against losing the first delta.
	waitRealtimeReady := func(jamID string) {
		if rtReady == nil {
			return
		}
		wait := s.cfg.Realtime.SubscribeWait.Std()
		if wait <= 0 {
			select {
			case <-rtReady:
			default:
			}
			return
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case ok := <-rtReady:
			if !ok && ctx.Err() == nil {
				log.Printf("chat: realtime subscribe unavailable jam=%s; sending anyway", jamID)
			}
		case <-timer.C:
			if ctx.Err() == nil {
				log.Printf("chat: realtime subscribe not ready after %s jam=%s; sending anyway", wait, jamID)
			}
		case <-ctx.Done():
		}
	}

	var jamID string
	var cursor string
	var sentID string
	var setupDur time.Duration
	sticky := false
	instrChanged := false
	sysChanged := false
	collectBefore := ""
	collectFresh := false
	collectGapMs := int64(0)
	defer func() {
		st := early.stats()
		// Burst is a streaming-delivery diagnostic: a non-streaming response is
		// delivered as one block by definition and must not inflate it.
		if req == nil || !req.streamingResponse {
			st.Burst = false
		}
		if tr := traceFrom(ctx); tr != nil {
			tr.setStreamStats(st)
		}
		if st.OneBlock {
			s.streamSingleBlocks.Add(1)
		}
		if st.Burst {
			s.streamBurstTurns.Add(1)
		}
		if st.ContentBytes > 0 || st.ReasoningBytes > 0 {
			firstStr, lastStr := "0s", "0s"
			if !st.FirstContent.IsZero() {
				firstStr = st.FirstContent.Sub(start).Round(time.Millisecond).String()
				lastStr = st.LastContent.Sub(start).Round(time.Millisecond).String()
			}
			log.Printf("chat: jam=%s req=%s stream stats (content_chunks=%d content_bytes=%d reasoning_chunks=%d reasoning_bytes=%d pub_bytes=%d rt_bytes=%d first_content=%s last_content=%s span=%s max_gap=%s reconnects=%d divergences=%d one_block=%v burst=%v terminal_only=%v run_end=%v final_msg=%v)",
				jamID, reqIDFromCtx(ctx), st.ContentChunks, st.ContentBytes, st.ReasoningChunks, st.ReasoningBytes,
				st.PubBytes, st.RtBytes, firstStr, lastStr, st.ContentSpan.Round(time.Millisecond), st.MaxContentGap.Round(time.Millisecond),
				st.PubReconnects, st.Divergences, st.OneBlock, st.Burst, early.terminalOnly, st.RunEnded, st.FinalMsgSeen)
		}
	}()
	defer func() {
		if retErr != nil && jamID != "" && (errors.Is(retErr, context.Canceled) || !pool.IsAccountNeutralError(retErr)) {
			s.sess.markRotate(key, "interrupted_turn")
		}
		if retErr != nil || jamID == "" {
			return
		}
		if !sticky && s.cfg.Upstream.PrewarmJams > 0 {
			s.ensurePrewarm(acc, jwt, org, model)
		}
		reqID := ""
		if tr := traceFrom(ctx); tr != nil {
			reqID = tr.getRequestID()
		}
		var knownUsage *upstream.Usage
		if req != nil && !req.usage.empty() {
			u := req.usage.Usage
			knownUsage = &u
		}
		s.collectTurnCache(acc, jwt, org, jamID, key, reqID, collectFresh, collectBefore, collectGapMs, start, knownUsage, affinityKey)
	}()
	sess := s.sess.get(key)
	rotateReason := s.sess.consumeRotate(key)
	if rotateReason != "" {
		log.Printf("chat: jam rebuild reason=context_rotate(%s) session=%s", rotateReason, key)
	}
	sysAction := s.systemChangeAction()
	if sess != nil && sess.jamID != "" {
		sysChanged = sess.systemSig != "" && sess.systemSig != systemSig
	}
	canStick := sess != nil && sess.jamID != "" && sess.uid == acc.UID &&
		sess.instrSig == instrSig &&
		(sess.model == "" || sess.model == model) &&
		rotateReason == "" &&
		(!sysChanged || sysAction == "append" || sysAction == "ignore")
	// Check under the per-session request lock, after any queued request has
	// completed. Clients may share a session header across different branches.
	if canStick && overridePrompt == "" && res != nil && !sess.continues(res.Footprint) {
		canStick = false
		log.Printf("chat: jam rebuild reason=history_branch")
	}
	if sess != nil && sess.jamID != "" && sysChanged && sysAction == "rebuild" && sess.uid == acc.UID {
		log.Printf("chat: jam rebuild reason=system_changed session=%s", key)
	}
	if canStick && sess.needsCursorResync {
		// The previous turn stopped at a committed transcript before the stream
		// itself ended, so late events from that turn may still sit after our
		// saved cursor. Re-anchor to the jam's current latest event before
		// posting the next message; otherwise those old transcripts replay as
		// the new answer. If we cannot re-anchor, start a fresh jam instead.
		latest := s.latestEventID(ctx, jwt, org, sess.jamID)
		if latest == "" {
			log.Printf("chat: jam rebuild reason=cursor_resync_unavailable session=%s", key)
			canStick = false
		} else {
			sess.lastEventID = latest
			sess.needsCursorResync = false
			s.sess.updateCursor(key, latest)
			s.sess.clearCursorResync(key)
		}
	}
	limit := s.cfg.Upstream.MaxPromptChars
	if limit <= 0 {
		limit = maxPromptChars
	}
	if canStick {
		sticky = true
		collectFresh = false
		collectGapMs = s.sess.idleGap(key)
		if tr := traceFrom(ctx); tr != nil {
			tr.setIdleGap(collectGapMs)
		}
		jamID = sess.jamID
		announceJam(jamID)
		cursor = sess.lastEventID
		msg := latestInput(req.Messages)
		if overridePrompt != "" {
			// A recovery attempt replaces the message so the model is told what
			// went wrong with the previous turn rather than asked again.
			msg = overridePrompt
		}
		if sysChanged && sysAction == "append" {
			if updated := systemText(req.Messages); updated != "" {
				if msg != "" {
					msg += "\n\n"
				}
				msg += "[Updated system instructions]\n" + updated
			}
		}
		if turnConstraint != "" {
			if msg != "" {
				msg += "\n\n"
			}
			msg += turnConstraint
		}
		if note := attachmentAliasNote(req.turnMedia); note != "" {
			if msg != "" {
				msg += "\n\n"
			}
			msg += note
		}
		if len(msg) > limit {
			return promptOverflow(limit)
		}
		// A session created before event cursors were tracked has no cursor;
		// seed it from the thread's latest event so old transcripts are not
		// mistaken for the new answer.
		if cursor == "" {
			cursor = s.latestEventID(ctx, jwt, org, jamID)
		}
		// Subscribe the realtime listener in parallel (announced earlier). Do not block
		// SendMessage on the subscribe ack by default: the turn-start happens ~1.5s
		// after the message is posted, so waiting here only adds setup latency.
		files, err = uploadMediaCached("turn", req.turnMedia)
		if err != nil {
			return err
		}
		waitRealtimeReady(jamID)
		sentID, err = s.sendTurnMessage(ctx, acc, jwt, org, jamID, msg, model, files)
		if err != nil {
			return err
		}
		setupDur = time.Since(start)
		s.sess.updateCursor(key, cursor)
		s.markExchange(ctx, jamID, len(msg), sticky, false, sysChanged)
	} else {
		if sess != nil && sess.uid == acc.UID && sess.jamID != "" {
			switch {
			case sess.instrSig != "" && sess.instrSig != instrSig:
				instrChanged = true
				log.Printf("chat: jam rebuild reason=instruction_changed session=%s", key)
			case sess.model != "" && sess.model != model:
				log.Printf("chat: jam rebuild reason=model_changed session=%s old=%s new=%s", key, sess.model, model)
			case sess.systemSig != "" && sess.systemSig != systemSig && sysAction == "rebuild":
				// Already logged above; keep trace flag.
			case sess.uid != acc.UID:
				log.Printf("chat: jam rebuild reason=account_changed session=%s", key)
			}
		}
		fullDirective := directive
		if turnConstraint != "" {
			if fullDirective != "" {
				fullDirective += "\n\n"
			}
			fullDirective += turnConstraint
		}
		fullPrompt, buildErr := checkedTranscript(req.Messages, fullDirective, limit)
		if buildErr != nil {
			return buildErr
		}
		freshMedia := s.freshJamMedia(ctx, req)
		if note := attachmentAliasNote(freshMedia); note != "" {
			fullPrompt += "\n\n" + note
			if len(fullPrompt) > limit {
				return promptOverflow(limit)
			}
		}
		files, err = uploadMediaCached("fresh", freshMedia)
		if err != nil {
			return err
		}
		if pre := s.takePrewarm(acc, org, model); pre != nil {
			// Release the placeholder local subscription right before the turn's
			// own listener attaches; the upstream scope stays subscribed for
			// realtime.unsubscribe_delay so the new Subscribe returns at once.
			if pre.unsub != nil {
				pre.unsub()
			}
			// A prewarmed blank jam has one automatic assistant turn already
			// finished. Seed the cursor after it so only this turn's output is
			// streamed and metered.
			jamID = pre.ID
			announceJam(jamID)
			cursor = pre.Cursor
			if cursor == "" {
				cursor = s.latestEventID(ctx, jwt, org, jamID)
			}
			waitRealtimeReady(jamID)
			sentID, err = s.sendTurnMessage(ctx, acc, jwt, org, jamID, fullPrompt, model, files)
			if err != nil {
				return err
			}
			setupDur = time.Since(start)
			log.Printf("chat: jam=%s fresh via prewarmed jam (setup=%s)", jamID, setupDur.Round(time.Millisecond))
		} else {
			// Announce the jam to the realtime listener only after CreateJam
			// returns. Subscribing to an id that does not exist yet gets no ack
			// from the realtime gateway, which forced the old pre-announce path
			// into a 1.3s subscribe retry raced against turn-start. A fresh jam
			// exists now, so the subscribe ack lands well before the first delta.
			preJamID := upstream.NewJamID()
			jam, err := s.client.CreateJamWithID(ctx, jwt, org, acc.DeviceID, fullPrompt, model, threadTitle(req.Messages), preJamID, upstreamFiles(files)...)
			if err != nil {
				return err
			}
			jamID = jam.ID
			if jamID == "" {
				jamID = preJamID
			}
			announceJam(jamID)
			setupDur = time.Since(start)
		}
		baseKey := ""
		userCount, lastReqSig := 0, ""
		if res != nil {
			baseKey = res.Selection.BaseKey
			if baseKey == "" && res.Selection.Source == "auto" {
				baseKey = res.Selection.Key
			}
			userCount, lastReqSig = res.Footprint.UserCount, res.Footprint.RequestSig
		}
		sess = &chatSession{
			jamID:      jamID,
			orgID:      org,
			uid:        acc.UID,
			baseKey:    baseKey,
			model:      model,
			instrSig:   instrSig,
			systemSig:  systemSig,
			userCount:  userCount,
			lastReqSig: lastReqSig,
		}
		s.sess.rebind(key, sess)
		s.sess.updateCursor(key, cursor)
		s.markExchange(ctx, jamID, len(fullPrompt), sticky, instrChanged, sysChanged)
	}
	boundary := pollBoundary{waiting: sticky || cursor != ""}
	if sentID > cursor {
		cursor = sentID
		boundary.waiting = false
		s.sess.updateCursor(key, cursor)
	}
	collectBefore = cursor
	collectFresh = !sticky

	// Prefer the documented public API when this account has an org API key:
	// it streams native SSE deltas (first byte well under a second) instead of
	// polling every couple of seconds. Accounts without a key keep the polling
	// path, so an un-migrated auths directory still works.
	if acc.APIKey != "" {
		newCursor, stoppedAtTranscript, err := s.streamViaPublic(ctx, acc.APIKey, jamID, cursor, s.firstTokenTimeout(model), emit, early)
		cursor = newCursor
		s.sess.updateCursor(key, cursor)
		if err == nil {
			if stoppedAtTranscript {
				// A committed transcript can arrive before the run's terminal
				// event. Remember that the cursor may still have trailing
				// events; the next warm turn re-anchors before sending.
				s.sess.markCursorResync(key)
			}
			if req != nil && req.usage.empty() {
				terminalEventID, _ := early.TerminalEvent()
				if !req.streamingResponse {
					if u := s.fetchTurnUsage(ctx, jwt, org, jamID, collectBefore, start); u != nil {
						req.usage.add(u)
					}
				} else if req.wantStreamUsage {
					if wait := s.streamingUsageWaitFor(model); wait > 0 {
						if u := s.fetchTurnUsageBoundedForEvent(ctx, wait, jwt, org, jamID, collectBefore, terminalEventID, start); u != nil {
							req.usage.add(u)
						}
					}
				}
			}
			log.Printf("chat: jam=%s req=%s done via public SSE (cursor=%s sticky=%v setup=%s first_reason=%s first=%s total=%s rt_bytes=%d)",
				jamID, reqIDFromCtx(ctx), cursor, sticky, setupDur.Round(time.Millisecond),
				time.Duration(firstReasonNanos.Load()).Round(time.Millisecond),
				time.Duration(firstEmitNanos.Load()).Round(time.Millisecond),
				time.Since(start).Round(time.Millisecond), early.RealtimeBytes())
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A broken/failed stream is not worth retrying through the slower path
		// unless it failed before producing anything.
		log.Printf("chat: jam=%s public SSE failed (%v); falling back to polling", jamID, err)
		if early.RealtimeBytes() > 0 || errors.Is(err, errNoProgress) || errors.Is(err, errPartialStream) {
			// A stalled stream is retryable on another account; falling back to
			// polling the same stuck jam would just spend another full timeout.
			return err
		}
	}

	poll := s.cfg.Upstream.PollInterval.Std()
	if poll <= 0 {
		poll = 1200 * time.Millisecond
	}
	deadline := time.Now().Add(s.cfg.Upstream.TurnTimeout.Std())
	if s.cfg.Upstream.TurnTimeout <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}

	stallTimeout := s.firstTokenTimeout(model)
	pollCtx, guard := withStall(ctx, stallTimeout)
	early.watch.Store(guard)
	var seenProgress uint64
	defer guard.Close()

	// Replay from the turn boundary if public SSE consumed the user
	// transcript but failed before producing any output.
	cursor = collectBefore
	seen := map[string]bool{}
	sawAssistant := false
	iter := 0
	noProgressPolls := 0
	lastStatus := ""
	// Track how much text this turn produced, and keep the last assistant
	// payload. When a turn ends with assistant events but no text, the payload
	// is the only way to tell why: the model spent it on tool calls, which this
	// gateway does not proxy.
	emitted := 0
	emitOnce := emit
	emit = func(text string) error {
		emitted++
		return emitOnce(text)
	}
	var lastAssistant []byte

	// Cross-event dedup for the two answer channels.
	//
	// Some models emit the answer as a type=="text" block first, then re-deliver
	// the same text through message_user on a following event. Emitting both
	// gives the client a doubled answer, so prose blocks are buffered and only
	// flushed if message_user never speaks during the turn.
	var proseBuf strings.Builder
	usedMessageUser := false

	// finish ends the turn. When it produced no text but the agent did speak,
	// the payload is the only record of why: the usual reason is that the turn
	// went into tool calls, which this gateway does not proxy.
	finish := func() error {
		if emitted == 0 && len(lastAssistant) > 0 {
			log.Printf("chat: jam=%s no message_user text; event bytes=%d", jamID, len(lastAssistant))
		}
		return s.flushProse(&proseBuf, usedMessageUser, emit)
	}

	for {
		iter++
		events, err := s.client.ListEvents(pollCtx, jwt, org, jamID, 50)
		if err != nil {
			if e := pollStallErr(ctx, guard, stallTimeout); e != nil {
				return e
			}
			log.Printf("chat: jam=%s poll#%d ListEvents: %v", jamID, iter, err)
			return err
		}
		newCount := 0
		newAssistant := false
		for _, ev := range events {
			if ev.ID == "" || seen[ev.ID] {
				continue
			}
			if cursor != "" && ev.ID <= cursor {
				continue // already consumed by an earlier turn or stream
			}
			seen[ev.ID] = true
			if ev.ID > cursor {
				cursor = ev.ID
				s.sess.updateCursor(key, cursor)
			}
			newCount++
			if !boundary.accept(ev) {
				continue
			}

			switch ev.Kind {
			case "assistant":
				var p upstream.AssistantPayload
				_ = json.Unmarshal(ev.Payload, &p)
				if p.Actor.Type != "agent" {
					continue
				}
				newAssistant = true
				lastAssistant = ev.Payload
				sawAssistant = true
				req.usage.add(p.Usage)
				// Native tool_use blocks naming declared client tools are
				// captured as standard tool calls (additive to the envelope).
				for _, b := range p.Blocks {
					if b.Type != "tool_use" || b.ToolName == "" || b.ToolName == "message_user" {
						continue
					}
					key := ev.ID + "|" + b.ToolCallID + "|" + b.ID
					early.noteNativeToolCall(key, b.ToolName, b.Args)
				}

				if txt, ok := upstream.ExtractMessageUserText(ev.Payload); ok && txt != "" {
					// Authoritative channel: drop any buffered prose copy.
					usedMessageUser = true
					proseBuf.Reset()
					if err := emit(txt); err != nil {
						return err
					}
				} else if prose := upstream.ExtractProseBlocks(ev.Payload); prose != "" {
					if !usedMessageUser {
						proseBuf.WriteString(prose)
					}
				}

				if upstream.IsFinalMessage(ev.Payload) {
					log.Printf("chat: jam=%s done after %d polls (message_user states=%v)",
						jamID, iter, upstream.MessageUserStates(ev.Payload))
					return nil
				}
			case "error":
				var ep upstream.ErrorPayload
				_ = json.Unmarshal(ev.Payload, &ep)
				if ep.Message != "" {
					log.Printf("chat: jam=%s error event code=%s", jamID, ep.Code)
					return fmt.Errorf("capy %s: %s", ep.Code, ep.Message)
				}
			case "control":
				var cp struct {
					Command struct {
						Type string `json:"type"`
					} `json:"command"`
				}
				_ = json.Unmarshal(ev.Payload, &cp)
				if cp.Command.Type == "stop" {
					return errors.New("capy turn stopped before completion")
				}
			}
		}

		// Decide whether the turn is over.
		st, stErr := s.client.GetJam(pollCtx, jwt, org, jamID)
		if stErr != nil {
			if e := pollStallErr(ctx, guard, stallTimeout); e != nil {
				return e
			}
			log.Printf("chat: jam=%s poll#%d GetJam: %v", jamID, iter, stErr)
		}
		status := ""
		if st != nil {
			status = st.Status
		}
		log.Printf("chat: jam=%s poll#%d events=%d new=%d status=%q sawAssistant=%v",
			jamID, iter, len(events), newCount, status, sawAssistant)
		if newAssistant {
			if tr := traceFrom(ctx); tr != nil {
				tr.markFirstFrame()
			}
		}

		progress := early.progress.Load()
		moved := progress != seenProgress
		seenProgress = progress
		if moved || newCount > 0 || status != lastStatus {
			guard.Touch()
			noProgressPolls = 0
		}
		lastStatus = status

		if st == nil || status != upstream.JamIdle || st.RunStatus == "running" {
			boundary.wasIdle = false
		}
		if st != nil {
			switch status {
			case upstream.JamFailed:
				return fmt.Errorf("capy run failed (status=%s)", status)
			case upstream.JamIdle:
				// Idle before we ever saw an agent turn means the run has not
				// started yet (the jam is created idle). Only treat idle as
				// completion once the agent has produced something.
				// GetJam may see idle just after ListEvents returned an
				// intermediate tool call. Drain the event list once more
				// before finishing, or the final will leak into the next turn.
				if sawAssistant && st.RunStatus != "running" && boundary.idleDrained(newCount, moved) {
					log.Printf("chat: jam=%s finished (idle after %d polls)", jamID, iter)
					return finish()
				}
			}
		}

		if newCount == 0 && !moved {
			noProgressPolls++
			if limit := s.cfg.Upstream.PollStallLimit; limit > 0 && noProgressPolls >= limit && !sawAssistant {
				if emitted > 0 {
					return finish()
				}
				return fmt.Errorf("no new events for %d polls: %w", noProgressPolls, errNoProgress)
			}
		}

		if time.Now().After(deadline) {
			return errors.New("capy turn timed out before completion")
		}

		select {
		case <-pollCtx.Done():
			if e := pollStallErr(ctx, guard, stallTimeout); e != nil {
				return e
			}
			return ctx.Err()
		case <-early.finalReady:
		case <-time.After(poll):
		}
	}
}

type pollBoundary struct {
	waiting bool
	wasIdle bool
}

func (b *pollBoundary) accept(ev upstream.Event) bool {
	if !b.waiting {
		return true
	}
	switch ev.Kind {
	case "message", "user":
		var p struct {
			Actor struct {
				Type string `json:"type"`
			} `json:"actor"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && (p.Actor.Type == "user" || p.Actor.Type == "") {
			b.waiting = false
		}
	case "error", "control":
		return true
	}
	return !b.waiting
}

func (b *pollBoundary) idleDrained(newCount int, moved bool) bool {
	ready := b.wasIdle && newCount == 0 && !moved
	b.wasIdle = true
	return ready
}

// errStopStream ends the SSE read loop early; it is not a failure.
var errPartialStream = errors.New("incomplete upstream response")
var errStopStream = errors.New("stop stream")

const (
	publicSSEMaxAttempts  = 3
	publicSSERetryBackoff = 150 * time.Millisecond
)

// publicStreamRetryable reports whether reconnecting the read-only SSE stream
// can recover the turn. Auth/client errors and stream-level upstream errors are
// terminal; transport/EOF/5xx failures are worth another attempt.
func publicStreamRetryable(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := err.Error()
	for _, code := range []string{"HTTP 400", "HTTP 401", "HTTP 403", "HTTP 404", "HTTP 405", "HTTP 422", "HTTP 429"} {
		if strings.Contains(msg, code) {
			return false
		}
	}
	return true
}

const (
	pubClientMax = 64
	pubClientTTL = 30 * time.Minute
)

// publicClient returns the cached public API client for an org API key. The
// client's transport pools connections; creating a new one per request forced
// a fresh proxy CONNECT + TLS handshake (0.8-2.4s) before the first SSE byte.
// The cache is bounded by size and idle TTL so removed/rotated account keys do
// not retain transports or key strings forever.
func (s *Server) publicClient(apiKey string) *publicapi.Client {
	now := time.Now()
	s.pubMu.Lock()
	if s.pubClients == nil {
		s.pubClients = map[string]*pubClientEntry{}
	}
	var evicted []*publicapi.Client
	if e := s.pubClients[apiKey]; e != nil && now.Sub(e.lastUsed) <= pubClientTTL {
		e.lastUsed = now
		c := e.client
		s.pubMu.Unlock()
		return c
	} else if e != nil {
		delete(s.pubClients, apiKey)
		evicted = append(evicted, e.client)
	}
	for k, e := range s.pubClients {
		if now.Sub(e.lastUsed) > pubClientTTL {
			delete(s.pubClients, k)
			evicted = append(evicted, e.client)
		}
	}
	for len(s.pubClients) >= pubClientMax {
		var oldestKey string
		var oldest *pubClientEntry
		for k, e := range s.pubClients {
			if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = k, e
			}
		}
		if oldest == nil {
			break
		}
		delete(s.pubClients, oldestKey)
		evicted = append(evicted, oldest.client)
	}
	c := publicapi.New(s.cfg, apiKey)
	s.pubClients[apiKey] = &pubClientEntry{client: c, apiKey: apiKey, lastUsed: now}
	s.pubMu.Unlock()
	for _, old := range evicted {
		old.CloseIdleConnections()
	}
	return c
}

// EvictPublicClient drops a cached public client when its account is removed
// or its API key changes.
func (s *Server) EvictPublicClient(apiKey string) {
	if apiKey == "" {
		return
	}
	s.pubMu.Lock()
	e := s.pubClients[apiKey]
	if e != nil {
		delete(s.pubClients, apiKey)
	}
	s.pubMu.Unlock()
	if e != nil {
		e.client.CloseIdleConnections()
	}
}

// streamViaPublic relays the thread's native SSE stream from the public API,
// emitting text as it arrives. cursor is the last event ID already consumed
// for this thread; only events after it are considered. It returns the latest
// event ID seen so the session can resume without replaying old transcripts.
//
// When the parallel realtime listener has already reported run-end and visible
// content was delivered, the public stream is cut short after a short grace so
// the turn does not hang on a transcript/end frame Capy sometimes never sends.
// The caller then marks the cursor for resync on the next warm turn.
func (s *Server) streamViaPublic(ctx context.Context, apiKey, jamID, cursor string, stallTimeout time.Duration, emit func(string) error, live ...*earlyStream) (lastID string, stoppedAtTranscript bool, retErr error) {
	pub := s.publicClient(apiKey)
	acc := publicapi.NewAccumulator()
	lastID = cursor
	var es *earlyStream
	if len(live) > 0 {
		es = live[0]
	}

	turn := s.cfg.Upstream.TurnTimeout.Std()
	if turn <= 0 {
		turn = 10 * time.Minute
	}
	streamCtx, guard := withStall(ctx, stallTimeout)
	if es != nil {
		es.watch.Store(guard)
	}
	defer guard.Close()
	turnCtx, cancel := context.WithTimeout(streamCtx, turn)
	defer cancel()
	earlyCtx, earlyCancel := context.WithCancel(turnCtx)
	defer earlyCancel()
	var earlyStopped atomic.Bool
	if es != nil {
		go func() {
			select {
			case <-es.RunEnded():
			case <-earlyCtx.Done():
				return
			}
			timer := time.NewTimer(earlyFinishGrace)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-earlyCtx.Done():
				return
			}
			if earlyCtx.Err() != nil || !es.HasContent() {
				return
			}
			earlyStopped.Store(true)
			earlyCancel()
		}()
	}

	emitted := 0
	sawWorking := false
	for attempt := 1; attempt <= publicSSEMaxAttempts; attempt++ {
		attemptStoppedAtTranscript := false
		var emitErr error
		err := pub.StreamThreadWithOptions(earlyCtx, jamID, publicapi.StreamOptions{After: lastID}, func(f publicapi.Frame) error {
			// Pure keepalive frames prove the socket is alive but not that the model
			// is making progress; they must not defeat the stall watchdog.
			if f.ID != "" {
				if lastID != "" && f.ID <= lastID {
					return nil // old event replayed despite the cursor
				}
				lastID = f.ID
			}
			if f.Event != "heartbeat" {
				guard.Touch()
			}
			switch f.Event {
			case "status":
				var st struct {
					Status string `json:"status"`
				}
				if json.Unmarshal([]byte(f.Data), &st) == nil {
					if st.Status == "working" {
						sawWorking = true
					} else if st.Status == "idle" && sawWorking && acc.Text() == "" {
						// Turn ended without any text (typically a tool-only turn);
						// let the caller fall back instead of waiting for a stall.
						return errStopStream
					}
				}
			}
			delta, ferr := acc.Frame(f)
			if ferr != nil {
				return ferr
			}
			if delta != "" {
				if tr := traceFrom(ctx); tr != nil {
					tr.markFirstFrame()
				}
				emitted++
				if e := emit(delta); e != nil {
					emitErr = e
					return e
				}
			}
			if acc.Done() {
				return errStopStream
			}
			// A new committed assistant transcript is authoritative and ends the
			// turn even if no turn/end frame arrived.
			if f.Event == "transcript" && f.ID != "" && acc.Text() != "" {
				var m struct {
					Source string `json:"source"`
				}
				if json.Unmarshal([]byte(f.Data), &m) == nil && m.Source == "assistant" {
					attemptStoppedAtTranscript = true
					return errStopStream
				}
			}
			return nil
		})

		if emitErr != nil {
			return lastID, false, emitErr
		}
		if earlyStopped.Load() {
			// Realtime run-end plus delivered content already settled this turn;
			// ending here avoids waiting on a late/missing public transcript.
			if emitted > 0 || acc.Text() != "" || (es != nil && es.HasContent()) {
				return lastID, true, nil
			}
		}
		if errors.Is(err, errStopStream) {
			if attemptStoppedAtTranscript || acc.Done() {
				return lastID, attemptStoppedAtTranscript && !acc.Done(), nil
			}
			// status=idle before any text: fall through to the final no-text error.
			err = nil
		}
		if err == nil {
			if acc.Done() {
				return lastID, false, nil
			}
			if emitted > 0 || acc.Text() != "" {
				err = fmt.Errorf("%w after %d chunks: unexpected EOF", errPartialStream, emitted)
			}
		}

		if err != nil {
			if acc.Err() != nil {
				return lastID, false, acc.Err()
			}
			if ctx.Err() != nil {
				return lastID, false, ctx.Err()
			}
			if stallTimeout > 0 && guard.Fired() && ctx.Err() == nil {
				return lastID, false, fmt.Errorf("no progress for %s: %w", stallTimeout, errNoProgress)
			}
			if publicStreamRetryable(ctx, err) && attempt < publicSSEMaxAttempts {
				if len(live) > 0 {
					live[0].notePublicReconnect()
				}
				log.Printf("chat: public SSE stream error (%v); reconnecting jam=%s req=%s attempt=%d/%d after=%s",
					err, jamID, reqIDFromCtx(ctx), attempt, publicSSEMaxAttempts, lastID)
				timer := time.NewTimer(publicSSERetryBackoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return lastID, false, ctx.Err()
				case <-earlyCtx.Done():
					timer.Stop()
					if earlyStopped.Load() && (emitted > 0 || acc.Text() != "" || (es != nil && es.HasContent())) {
						return lastID, true, nil
					}
					if turnCtx.Err() != nil {
						if stallTimeout > 0 && guard.Fired() && ctx.Err() == nil {
							return lastID, false, fmt.Errorf("no progress for %s: %w", stallTimeout, errNoProgress)
						}
						return lastID, false, turnCtx.Err()
					}
				case <-turnCtx.Done():
					timer.Stop()
					if earlyStopped.Load() && (emitted > 0 || acc.Text() != "" || (es != nil && es.HasContent())) {
						return lastID, true, nil
					}
					if stallTimeout > 0 && guard.Fired() && ctx.Err() == nil {
						return lastID, false, fmt.Errorf("no progress for %s: %w", stallTimeout, errNoProgress)
					}
					return lastID, false, turnCtx.Err()
				case <-timer.C:
				}
				continue
			}
			if emitted > 0 {
				return lastID, false, fmt.Errorf("%w after %d chunks: %w", errPartialStream, emitted, err)
			}
			return lastID, false, err
		}
		break
	}
	if acc.Err() != nil {
		return lastID, false, acc.Err()
	}
	if acc.Text() == "" {
		if stallTimeout > 0 && guard.Fired() && ctx.Err() == nil {
			return lastID, false, fmt.Errorf("no progress for %s: %w", stallTimeout, errNoProgress)
		}
		return lastID, false, fmt.Errorf("public stream produced no text")
	}
	return lastID, stoppedAtTranscript && !acc.Done(), nil
}

// reasoningFallbackAllowed reports whether a reasoning-only turn may be
// surfaced as assistant content. Forced tool calls are excluded: returning the
// model's thinking as plain content there would fake a successful turn and
// skip the required tool.
func (s *Server) reasoningFallbackAllowed(req *chatRequest) bool {
	if req == nil || !s.cfg.Server.ReasoningAsContent {
		return false
	}
	policy := req.toolPolicy
	if policy.Mode == "" {
		var err error
		_, policy, err = resolveTools(req)
		if err != nil {
			return false
		}
	}
	return policy.Mode != toolChoiceRequired && policy.Mode != toolChoiceNamed
}

// firstTokenTimeout returns the no-progress budget for a model.
func (s *Server) firstTokenTimeout(model string) time.Duration {
	if d, ok := s.cfg.Upstream.FirstTokenByModel[model]; ok && d.Std() > 0 {
		return d.Std()
	}
	return s.cfg.Upstream.FirstTokenTimeout.Std()
}

// pollStallErr maps a cancelled poll context to a stall error only when the
// watchdog fired and the caller's own context is still alive.
func pollStallErr(parent context.Context, g *stallGuard, timeout time.Duration) error {
	if g != nil && g.Fired() && parent.Err() == nil {
		return fmt.Errorf("no progress for %s: %w", timeout, errNoProgress)
	}
	if err := parent.Err(); err != nil {
		return err
	}
	return nil
}

// isDeviceOffline reports whether the failure is Capy refusing to create a
// thread because nothing is connected to that device's tunnel.
func isDeviceOffline(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "device is offline")
}

// retryableUpstream reports whether a failed attempt is worth repeating on a
// different account.
//
// The case that motivated this: an account whose Capy device is not connected
// answers every jam creation with 400 "This device is offline". That is not a
// problem with the request, so another account usually succeeds. Deterministic
// failures (bad request, rejected credential) must not be retried, or a broken
// account would burn the whole rotation budget on every call.
func retryableUpstream(err error) bool {
	if err == nil || errors.Is(err, publicapi.ErrFileUpload) {
		return false
	}
	// Request-level or model-validation failures are deterministic for this
	// request; rotating accounts would only burn the rotation budget and
	// unfairly taint healthy accounts.
	if pool.IsClientError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"device is offline",
		"502", "503", "504",
		"429", "rate limit", "too many requests",
		"timeout", "deadline exceeded", "no progress", "no new events",
		"connection reset", "connection refused",
		"no healthy",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// errEmptyTurn means the upstream finished a turn without any assistant text.
var errEmptyTurn = errors.New("the model completed the turn without producing text")

// emptyTurnRecovery is sent to the same thread when a turn ends with no text.
//
// Capy's models act on the device. A turn spent on tool calls ends with no
// assistant text, which a caller can only read as an empty answer. Asking once
// more, with the failure named, usually produces the text: measured against an
// agent-style system prompt, the recovery turn answered where the first did
// not.
const emptyTurnRecovery = "Your previous turn produced no visible text at all. " +
	"Deliver the answer now by calling the message_user tool with state \"final\" and the full answer in its text field. " +
	"Do not use any other tools, do not run commands, do not read or write files."

// turnHandlers are the client-facing sinks for one chat request.
type turnHandlers struct {
	text      func(string) error
	reasoning func(string) error
	tools     func([]openAIToolCall) error
}

// turnOutcome summarizes what one completed request delivered.
type turnOutcome struct {
	TextChunks int
	ToolCalls  int
	ReplySig   string
}

// runWithRotation runs one exchange, moving to another account when the attempt
// fails for a reason that a different account could avoid.
//
// Once anything has been emitted the answer is already on the wire, so a retry
// would duplicate text; in that case the error is returned as-is and the caller
// keeps the partial answer.
func (s *Server) runWithRotation(ctx context.Context, key string, req *chatRequest, model string, h turnHandlers) (turnOutcome, error) {
	// Serialize concurrent requests for one conversation so they cannot post
	// into the same jam at once or create two jams for the same key.
	if s.cfg.Pool.SessionSticky && key != "" {
		unlock, err := s.sess.lockKey(ctx, key)
		if err != nil {
			return turnOutcome{}, err
		}
		defer unlock()
	}
	tries := s.cfg.Upstream.MaxRotate
	if tries <= 0 {
		tries = 1
	}
	toolSpecs := req.toolSpecs
	policy := req.toolPolicy
	if policy.Mode == "" {
		var perr error
		toolSpecs, policy, perr = resolveTools(req)
		if perr != nil {
			// handleChat rejects bad policies before we get here; keep a safe
			// fallback for direct unit-test callers.
			toolSpecs = nil
			policy = defaultToolPolicy()
		}
	}
	toolsEnabled := len(toolSpecs) > 0
	var (
		tried   []string
		lastErr error
	)
	wantModel := s.modelFilter(model)
	res := sessionFrom(ctx)
	affinityUID := ""
	if s.cfg.Pool.CacheAffinity {
		if affinityKey := cacheAffinityKeyFor(model, res); affinityKey != "" {
			affinityUID = s.pool.CacheAffinityUID(affinityKey)
		}
	}
	var (
		replyMu    sync.Mutex
		replyText  strings.Builder
		replyCalls []openAIToolCall
	)
	for attempt := 0; attempt < tries; attempt++ {
		preferUID := ""
		if s.cfg.Pool.SessionSticky && key != "" {
			if sess := s.sess.get(key); sess != nil && sess.jamID != "" {
				preferUID = sess.uid
			}
		}
		l, err := s.pool.AcquireModelPinnedAffinity(ctx, tried, "", wantModel, preferUID, affinityUID, s.cfg.Pool.StickyWait.Std())
		if err != nil {
			if lastErr != nil {
				return turnOutcome{}, fmt.Errorf("%v (after %d account(s): %w)", lastErr, attempt, err)
			}
			return turnOutcome{}, err
		}
		uid := l.Acc.UID
		noteAccount(ctx, uid, attempt+1)

		var attemptTTFT atomic.Int64 // successful attempt's first-token lag in ns
		try := func(prompt string) (textChunks, toolCalls int, err error) {
			attemptStart := time.Now()
			var firstAt atomic.Int64
			markFirst := func() {
				if firstAt.Load() == 0 {
					firstAt.CompareAndSwap(0, int64(time.Since(attemptStart)))
				}
			}
			defer func() {
				if err == nil && firstAt.Load() > 0 {
					attemptTTFT.Store(firstAt.Load())
				} else {
					attemptTTFT.Store(0)
				}
			}()
			emitText := func(text string) error {
				markFirst()
				replyMu.Lock()
				replyText.WriteString(text)
				replyMu.Unlock()
				textChunks++
				if h.text == nil {
					return nil
				}
				return h.text(text)
			}
			emitReasoning := h.reasoning
			if emitReasoning != nil {
				orig := emitReasoning
				emitReasoning = func(text string) error {
					markFirst()
					return orig(text)
				}
			}
			if !toolsEnabled {
				err = s.runExchange(ctx, l, key, req, model, prompt, emitText, emitReasoning)
				return textChunks, 0, err
			}
			gate := newToolGatePolicy(toolSpecs, policy, emitText, func(calls []openAIToolCall) error {
				replyMu.Lock()
				for _, c := range calls {
					replyCalls = append(replyCalls, c)
				}
				replyMu.Unlock()
				toolCalls += len(calls)
				if h.tools == nil {
					return nil
				}
				return h.tools(calls)
			}, func() {
				markFirst()
				if tr := traceFrom(ctx); tr != nil {
					tr.markFirstToken()
				}
			})
			err = s.runExchange(ctx, l, key, req, model, prompt, gate.Write, emitReasoning)
			if err == nil && (gate.Pending() || gate.forced()) {
				err = gate.Finish()
			}
			if errors.Is(err, errInvalidToolCall) {
				s.invalidToolCalls.Add(1)
			}
			return textChunks, toolCalls, err
		}

		textChunks, toolCalls, err := try("")
		if err == nil && textChunks == 0 && toolCalls == 0 && ctx.Err() == nil {
			// One recovery attempt before giving up: an empty turn is usually the
			// model spending the turn on tools, and saying so plainly often works.
			log.Printf("chat: account %s produced no text; asking again", uid)
			recovery := emptyTurnRecovery
			if policy.Mode == toolChoiceRequired || policy.Mode == toolChoiceNamed {
				recovery = toolCorrectionPromptPolicy(toolSpecs, "your previous turn produced no tool call", policy)
			}
			t2, tc2, err2 := try(recovery)
			textChunks += t2
			toolCalls += tc2
			err = err2
			if err == nil && textChunks == 0 && toolCalls == 0 {
				if policy.Mode == toolChoiceRequired || policy.Mode == toolChoiceNamed {
					err = invalidTool("tool_choice requires a tool call, but the model returned no tool call")
					s.invalidToolCalls.Add(1)
				} else {
					err = errEmptyTurn
				}
			}
		} else if errors.Is(err, errInvalidToolCall) && textChunks == 0 && toolCalls == 0 && ctx.Err() == nil {
			// Best practice for structured tool input is validate-then-retry
			// once with the validation error in the prompt, then fail visibly
			// instead of looping or executing malformed arguments.
			reason := strings.TrimPrefix(err.Error(), "invalid tool call: ")
			log.Printf("chat: account %s produced an invalid tool call (%s); asking once more", uid, reason)
			t2, tc2, err2 := try(toolCorrectionPromptPolicy(toolSpecs, reason, policy))
			textChunks += t2
			toolCalls += tc2
			err = err2
			if err == nil && textChunks == 0 && toolCalls == 0 {
				err = errInvalidToolCall
				s.invalidToolCalls.Add(1)
			}
		}

		replyMu.Lock()
		replySig := replyDigest(replyText.String(), replyCalls)
		histSig := nextHistorySig(req.Messages, replyText.String(), replyCalls)
		replyMu.Unlock()
		out := turnOutcome{TextChunks: textChunks, ToolCalls: toolCalls, ReplySig: replySig}
		// TTFT is a streaming metric: time to the first token the caller sees.
		// A non-streaming turn only produces a whole body, so its first-token
		// time would just duplicate TTFB and skew the account selector.
		if err == nil && req != nil && req.streamingResponse {
			if v := attemptTTFT.Load(); v > 0 {
				l.NoteFirstToken(time.Duration(v))
			}
		}
		l.NoteResult(err)
		l.Release()

		if err == nil {
			if res != nil && (textChunks > 0 || toolCalls > 0) {
				s.sess.markTurn(key, res.Footprint, replySig, histSig, res.InstrSig, res.SystemSig)
			}
			return out, nil
		}
		lastErr = err
		if textChunks > 0 || toolCalls > 0 || ctx.Err() != nil || !retryableUpstream(err) {
			return out, err
		}
		tried = append(tried, uid)
		s.rotations.Add(1)
		log.Printf("chat: account %s failed (%v); rotating to another account", uid, err)
	}
	return turnOutcome{}, lastErr
}

// flushProse emits buffered text-block output when message_user never spoke
// during the turn. Without this, a model that only ever writes prose blocks
// would return an empty answer.
func (s *Server) flushProse(buf *strings.Builder, usedMessageUser bool, emit func(string) error) error {
	if usedMessageUser || buf.Len() == 0 {
		return nil
	}
	txt := buf.String()
	buf.Reset()
	return emit(txt)
}

// blockingChat aggregates the stream into a single non-streaming response.
func (s *Server) blockingChat(w http.ResponseWriter, r *http.Request, req *chatRequest, model, key string) {
	res, aerr := s.runBlocking(r.Context(), req, model, key)
	if aerr != nil {
		if aerr.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(aerr.RetryAfter))
		}
		writeErr(w, aerr.Status, aerr.Code, aerr.Message)
		return
	}
	if len(res.ToolCalls) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-capy-" + nowString(),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   req.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": nil, "tool_calls": res.ToolCalls},
				"finish_reason": "tool_calls",
			}},
			"usage": req.usage.chat(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-capy-" + nowString(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": res.Text},
			"finish_reason": "stop",
		}},
		"usage": req.usage.chat(),
	})
}

// streamChat emits OpenAI chunk frames as assistant text arrives.
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, req *chatRequest, model, key string) {
	s.runStreamChat(w, r, req, model, key, func(st *sseStream) chatStreamSink {
		return newOpenAIChatSink(st, req)
	})
}

// startSSEHeartbeat writes an SSE comment when no data frame has been written
// for interval. When a stream is supplied, heartbeat writes go through the
// stream's write deadline/error path so a dead client cancels the turn too.
// The returned stop function is idempotent and waits for the ticker goroutine,
// so no writes happen after the handler returns.
func startSSEHeartbeat(w http.ResponseWriter, flusher http.Flusher, mu *sync.Mutex, lastData *atomic.Int64, interval time.Duration, streams ...*sseStream) func() {
	if interval <= 0 {
		return func() {}
	}
	var st *sseStream
	if len(streams) > 0 {
		st = streams[0]
	}
	stop := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastData.Load())) < interval {
					continue
				}
				mu.Lock()
				if st != nil {
					st.writeFrameLocked([]byte(": keepalive\n\n"))
					mu.Unlock()
					if st.Err() != nil {
						return
					}
					continue
				}
				clear := beginWriteDeadline(w, sseWriteTimeout)
				_, err := w.Write([]byte(": keepalive\n\n"))
				if err == nil && flusher != nil {
					flusher.Flush()
				}
				clear()
				mu.Unlock()
				if err != nil {
					log.Printf("sse: heartbeat write failed: %v", err)
					return
				}
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		wg.Wait()
	}
}

func finishOr(f *string) any {
	if f == nil {
		return nil
	}
	return *f
}

func strPtr(s string) *string { return &s }

func nowString() string {
	return strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "")
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": code, "code": code},
	})
}
