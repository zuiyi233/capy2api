package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"capy2api/internal/netutil"
)

// Multimodal input support.
//
// Capy's public API accepts file attachments by first declaring them at
// POST /api/v1/files, PUTting bytes to the returned presigned URL, then sending
// the resulting fileIds in the message's `files` array. The gateway resolves
// inline images and generic files (HTML, SVG, PDF, text, ...) from OpenAI Chat,
// Anthropic Messages and OpenAI Responses requests, uploads them with the
// selected account's org API key, and attaches them to the latest upstream turn.
//
// The gateway never renders attachments itself: arbitrary file types are
// supported, while image content blocks are checked against their actual bytes
// and remote fetches stay inside the public-address SSRF guard.

const (
	maxTurnMediaFiles           = 8
	maxHistoryMediaFiles        = 24
	maxTurnMediaBytes           = 20 << 20
	maxTurnMediaTotal           = 40 << 20
	mediaFetchTimeout           = 20 * time.Second
	mediaFetchLimit             = 15 * time.Second
	mediaResolveConcurrency     = 4
	mediaUploadConcurrency      = 4
	maxDataURIPayloadMultiplier = 2
	defaultMediaPrompt          = "[The user attached image(s) without text; analyze the attached image(s).]"
	defaultFilePrompt           = "[The user attached file(s) without text; inspect the attached file(s).]"
)

var errInvalidMedia = errors.New("invalid media")

type mediaError struct{ reason string }

func (e *mediaError) Error() string { return "invalid media: " + e.reason }
func (e *mediaError) Unwrap() error { return errInvalidMedia }

func invalidMedia(format string, args ...any) error {
	return &mediaError{reason: fmt.Sprintf(format, args...)}
}

// chatImage is one attachment reference carried inside a chatMessage. URL may
// be a data: URI or an http(s) URL. Kind is empty (or "image") for image
// content blocks and "file" for generic file/document attachments.
type chatImage struct {
	URL       string
	MediaType string
	Filename  string
	Kind      string
}

func (c chatImage) isFile() bool { return strings.EqualFold(strings.TrimSpace(c.Kind), "file") }

type resolvedMedia struct {
	Filename    string
	MediaType   string
	Data        []byte
	Aliases     []string
	Occurrences int
}

var errMediaTotalLimit = fmt.Errorf("attached files exceed the %d MB total limit", maxTurnMediaTotal>>20)

type mediaBudget struct {
	mu   sync.Mutex
	used int64
	max  int64
}

func newMediaBudget(max int64) *mediaBudget { return &mediaBudget{max: max} }

func (b *mediaBudget) reserve(n int) error {
	if b == nil || n <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+int64(n) > b.max {
		return errMediaTotalLimit
	}
	b.used += int64(n)
	return nil
}

func mediaContentDigest(mediaType string, data []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte(mediaType))
	h.Write([]byte{0})
	h.Write(data)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func totalResolvedBytes(media []resolvedMedia) int {
	total := 0
	for _, m := range media {
		total += len(m.Data)
	}
	return total
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// uploadedTurnFile is an uploaded attachment with both the public API
// reference and the descriptor fields required by the desktop app endpoints.
type uploadedTurnFile struct {
	FileID    string
	Name      string
	MediaType string
	SizeBytes int64
}

type openAIPartSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type openAIFileObject struct {
	FileID    string `json:"file_id"`
	Filename  string `json:"filename"`
	FileData  string `json:"file_data"`
	MediaType string `json:"media_type"`
	URL       string `json:"url"`
	FileURL   string `json:"file_url"`
	Data      string `json:"data"`
}

type openAIContentPart struct {
	Type      string            `json:"type"`
	ImageURL  json.RawMessage   `json:"image_url"`
	File      json.RawMessage   `json:"file"`
	InputFile json.RawMessage   `json:"input_file"`
	URL       string            `json:"url"`
	FileURL   string            `json:"file_url"`
	MediaType string            `json:"media_type"`
	Data      string            `json:"data"`
	Filename  string            `json:"filename"`
	Title     string            `json:"title"`
	FileID    string            `json:"file_id"`
	FileData  string            `json:"file_data"`
	Source    *openAIPartSource `json:"source"`
}

func dataURIFromInline(mediaType, raw string) string {
	mt := normalizeMimeType(mediaType)
	if mt == "" {
		mt = "application/octet-stream"
	}
	return "data:" + mt + ";base64," + strings.TrimSpace(raw)
}

// attachmentURLFromPart resolves URL/data/file_id fields shared by image and
// file parts. file_id is preserved as a file_id: pseudo URL so the resolver can
// return a precise 400 telling the caller to send inline data or a URL.
func attachmentURLFromPart(urlStr, data, fileData, fileID, mediaType string) string {
	if u := strings.TrimSpace(urlStr); u != "" {
		return u
	}
	if d := strings.TrimSpace(data); d != "" {
		if strings.HasPrefix(strings.ToLower(d), "data:") {
			return d
		}
		return dataURIFromInline(mediaType, d)
	}
	if fd := strings.TrimSpace(fileData); fd != "" {
		if strings.HasPrefix(strings.ToLower(fd), "data:") {
			return fd
		}
		return dataURIFromInline(mediaType, fd)
	}
	if id := strings.TrimSpace(fileID); id != "" {
		return "file_id:" + id
	}
	return ""
}

func partFileAttachment(p openAIContentPart) chatImage {
	out := chatImage{
		Kind:      "file",
		MediaType: strings.TrimSpace(p.MediaType),
		Filename:  strings.TrimSpace(p.Filename),
	}
	if out.Filename == "" {
		out.Filename = strings.TrimSpace(p.Title)
	}
	urlStr, mediaType, filename, fileData := p.URL, out.MediaType, out.Filename, p.FileData
	if strings.TrimSpace(urlStr) == "" {
		urlStr = strings.TrimSpace(p.FileURL)
	}
	fileID := p.FileID
	applyObject := func(raw json.RawMessage) {
		trim := bytes.TrimSpace(raw)
		if len(trim) == 0 || string(trim) == "null" {
			return
		}
		var obj openAIFileObject
		if json.Unmarshal(trim, &obj) != nil {
			var s string
			if json.Unmarshal(trim, &s) == nil && urlStr == "" && s != "" {
				urlStr = s
			}
			return
		}
		if urlStr == "" {
			urlStr = obj.URL
		}
		if urlStr == "" {
			urlStr = obj.FileURL
		}
		if mediaType == "" {
			mediaType = obj.MediaType
		}
		if filename == "" {
			filename = obj.Filename
		}
		if fileData == "" {
			fileData = obj.FileData
		}
		if fileID == "" {
			fileID = obj.FileID
		}
		if urlStr == "" && strings.TrimSpace(obj.Data) != "" {
			urlStr = attachmentURLFromPart("", obj.Data, "", "", mediaType)
		}
	}
	applyObject(p.File)
	applyObject(p.InputFile)
	if p.Source != nil {
		src := p.Source
		switch strings.ToLower(strings.TrimSpace(src.Type)) {
		case "url":
			if urlStr == "" {
				urlStr = strings.TrimSpace(src.URL)
			}
		case "base64":
			if mediaType == "" {
				mediaType = strings.TrimSpace(src.MediaType)
			}
			if urlStr == "" && strings.TrimSpace(src.Data) != "" {
				urlStr = dataURIFromInline(mediaType, src.Data)
			}
		case "text":
			if mediaType == "" {
				mediaType = strings.TrimSpace(src.MediaType)
				if mediaType == "" {
					mediaType = "text/plain"
				}
			}
			if urlStr == "" && strings.TrimSpace(src.Data) != "" {
				mt := normalizeMimeType(mediaType)
				if mt == "" {
					mt = "application/octet-stream"
				}
				urlStr = "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString([]byte(src.Data))
			}
		default:
			if urlStr == "" && strings.TrimSpace(src.URL) != "" {
				urlStr = strings.TrimSpace(src.URL)
			}
		}
	}
	out.MediaType = mediaType
	out.Filename = filename
	out.URL = attachmentURLFromPart(urlStr, "", fileData, fileID, mediaType)
	return out
}

func partImageAttachment(p openAIContentPart) chatImage {
	img := chatImage{MediaType: strings.TrimSpace(p.MediaType), Filename: strings.TrimSpace(p.Filename)}
	if img.Filename == "" {
		img.Filename = strings.TrimSpace(p.Title)
	}
	if len(bytes.TrimSpace(p.ImageURL)) > 0 {
		var s string
		if json.Unmarshal(p.ImageURL, &s) == nil {
			img.URL = strings.TrimSpace(s)
		} else {
			var obj struct {
				URL       string `json:"url"`
				MediaType string `json:"media_type"`
				Filename  string `json:"filename"`
				FileID    string `json:"file_id"`
			}
			if json.Unmarshal(p.ImageURL, &obj) == nil {
				img.URL = strings.TrimSpace(obj.URL)
				if img.MediaType == "" {
					img.MediaType = strings.TrimSpace(obj.MediaType)
				}
				if img.Filename == "" {
					img.Filename = strings.TrimSpace(obj.Filename)
				}
				if img.URL == "" && strings.TrimSpace(obj.FileID) != "" {
					img.URL = "file_id:" + strings.TrimSpace(obj.FileID)
				}
			}
		}
	}
	if img.URL == "" {
		img.URL = attachmentURLFromPart(p.URL, p.Data, p.FileData, p.FileID, img.MediaType)
	}
	return img
}

// parseOpenAIContentParts parses OpenAI Chat content parts into image and file
// attachments. Unknown parts are ignored.
func parseOpenAIContentParts(raw json.RawMessage) (images, files []chatImage) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var parts []openAIContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, nil
	}
	for _, p := range parts {
		switch strings.ToLower(strings.TrimSpace(p.Type)) {
		case "image_url", "input_image", "image":
			if img := partImageAttachment(p); img.URL != "" {
				images = append(images, img)
			}
		case "file", "input_file", "document":
			if f := partFileAttachment(p); f.URL != "" {
				files = append(files, f)
			}
		}
	}
	return images, files
}

// parseOpenAIImageParts returns only image content parts. It remains the
// canonical helper for image-only callers such as digesting and legacy tests.
func parseOpenAIImageParts(raw json.RawMessage) []chatImage {
	images, _ := parseOpenAIContentParts(raw)
	return images
}

func splitAttachments(atts []chatImage) (images, files []chatImage) {
	for _, a := range atts {
		if a.isFile() {
			files = append(files, a)
		} else {
			images = append(images, a)
		}
	}
	return images, files
}

func messageAttachments(m chatMessage) []chatImage {
	if m.Role != "user" && m.Role != "tool" {
		return nil
	}
	out := make([]chatImage, 0, len(m.Images)+len(m.Files))
	out = append(out, m.Images...)
	out = append(out, m.Files...)
	rawImages, rawFiles := parseOpenAIContentParts(m.Content)
	out = append(out, rawImages...)
	out = append(out, rawFiles...)
	return out
}

func attachmentResolveKey(att chatImage) string {
	kind := "image"
	if att.isFile() {
		kind = "file"
	}
	return kind + "\x00" + normalizeMimeType(att.MediaType) + "\x00" + strings.TrimSpace(att.URL)
}

func attachmentIdentityKey(att chatImage) string {
	return attachmentResolveKey(att) + "\x00" + strings.TrimSpace(att.Filename)
}

// turnAttachments returns attachments newly introduced by the current turn:
// attachments in the newest user message, or attachments embedded in tool
// results that follow it. Pure-text tool continuations carry no new media.
func turnAttachments(msgs []chatMessage) []chatImage {
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		// Tool-result continuations (for example Responses input containing only
		// function_call_output, or Anthropic tool_result turns) can carry embedded
		// images/files without repeating a user message. Collect attachments from
		// the trailing tool messages so those files still reach the model.
		start := len(msgs)
		for start > 0 && msgs[start-1].Role == "tool" {
			start--
		}
		var toolAtts []chatImage
		for i := start; i < len(msgs); i++ {
			toolAtts = append(toolAtts, messageAttachments(msgs[i])...)
		}
		return toolAtts
	}
	var toolAtts []chatImage
	for i := lastUser + 1; i < len(msgs); i++ {
		if msgs[i].Role == "tool" {
			toolAtts = append(toolAtts, messageAttachments(msgs[i])...)
		}
	}
	if len(toolAtts) > 0 {
		return toolAtts
	}
	if strings.TrimSpace(trailingToolResults(msgs)) != "" {
		return nil
	}
	return messageAttachments(msgs[lastUser])
}

// turnImages returns only image attachments from the newest user message. It
// stays as a compatibility wrapper over turnAttachments.
func turnImages(msgs []chatMessage) []chatImage {
	atts := turnAttachments(msgs)
	var out []chatImage
	for _, a := range atts {
		if !a.isFile() {
			out = append(out, a)
		}
	}
	return out
}

// attachmentSummary renders a compact placeholder for a message whose body is
// only attachments. Image-only wording stays identical to earlier releases.
func attachmentSummary(atts []chatImage) string {
	imageCount, fileCount := 0, 0
	for _, a := range atts {
		if a.isFile() {
			fileCount++
		} else {
			imageCount++
		}
	}
	if fileCount == 0 {
		if imageCount <= 1 {
			return "[attached image]"
		}
		return fmt.Sprintf("[attached %d images]", imageCount)
	}
	parts := make([]string, 0, len(atts))
	for _, a := range atts {
		if !a.isFile() {
			parts = append(parts, "image")
			continue
		}
		name := strings.TrimSpace(a.Filename)
		if name == "" {
			parts = append(parts, "file")
		} else {
			parts = append(parts, "file: "+sanitizeFilename(name))
		}
	}
	return "[attached " + strings.Join(parts, ", ") + "]"
}

func imageDigestForMessage(m chatMessage) string {
	atts := messageAttachments(m)
	if len(atts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(atts))
	for _, att := range atts {
		kind := "img"
		if att.isFile() {
			kind = "file"
		}
		sum := digestParts(kind, strings.TrimSpace(att.MediaType), strings.TrimSpace(att.Filename), strings.TrimSpace(att.URL))
		parts = append(parts, sum)
	}
	return digestParts(parts...)
}

func turnAttachmentsFromMessagesNoTool(msgs []chatMessage) []chatImage {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		return messageAttachments(msgs[i])
	}
	return nil
}

func turnImagesFromMessagesNoTool(msgs []chatMessage) []chatImage {
	atts := turnAttachmentsFromMessagesNoTool(msgs)
	var out []chatImage
	for _, a := range atts {
		if !a.isFile() {
			out = append(out, a)
		}
	}
	return out
}

func attachmentOnlyPrompt(msgs []chatMessage) string {
	atts := turnAttachmentsFromMessagesNoTool(msgs)
	if len(atts) == 0 {
		return ""
	}
	imageCount, fileCount := 0, 0
	for _, a := range atts {
		if a.isFile() {
			fileCount++
		} else {
			imageCount++
		}
	}
	if fileCount == 0 {
		if imageCount == 1 {
			return defaultMediaPrompt
		}
		return fmt.Sprintf("[The user attached %d images without text; analyze the attached images.]", imageCount)
	}
	if imageCount == 0 {
		if fileCount == 1 {
			return defaultFilePrompt
		}
		return fmt.Sprintf("[The user attached %d files without text; inspect the attached files.]", fileCount)
	}
	return fmt.Sprintf("[The user attached %d image(s) and %d file(s) without text; inspect the attached attachments.]", imageCount, fileCount)
}

func imageOnlyPrompt(msgs []chatMessage) string { return attachmentOnlyPrompt(msgs) }

// resolveMediaBatch resolves attachments concurrently with a shared memory
// budget. Identical sources (same kind/declared type/URL) are decoded or
// fetched once even when referenced under multiple filenames. In strict mode
// the first error aborts the batch; in best-effort mode bad historical
// attachments are logged and skipped.
func resolveMediaBatch(ctx context.Context, atts []chatImage, budget *mediaBudget, concurrency int, strict bool) ([]resolvedMedia, error) {
	if len(atts) == 0 {
		return nil, nil
	}
	if budget == nil {
		budget = newMediaBudget(maxTurnMediaTotal)
	}
	if concurrency <= 0 {
		concurrency = mediaResolveConcurrency
	}
	type batchGroup struct {
		firstIndex int
		att        chatImage
		src        resolvedSource
		err        error
	}
	groups := make([]*batchGroup, 0, len(atts))
	byKey := make(map[string]*batchGroup, len(atts))
	groupAt := make([]*batchGroup, len(atts))
	for i, att := range atts {
		key := attachmentResolveKey(att)
		g, ok := byKey[key]
		if !ok {
			g = &batchGroup{firstIndex: i, att: att}
			byKey[key] = g
			groups = append(groups, g)
		}
		groupAt[i] = g
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, g := range groups {
		wg.Add(1)
		go func(g *batchGroup) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				g.err = ctx.Err()
				return
			}
			if ctx.Err() != nil {
				g.err = ctx.Err()
				return
			}
			g.src, g.err = loadAttachmentSource(ctx, g.att, g.firstIndex+1, budget)
		}(g)
	}
	wg.Wait()
	if strict {
		for i := range atts {
			if g := groupAt[i]; g.err != nil {
				return nil, g.err
			}
		}
	}
	var out []resolvedMedia
	seen := make(map[[32]byte]int, len(atts))
	for i, att := range atts {
		g := groupAt[i]
		if g.err != nil {
			if strict {
				return nil, g.err
			}
			log.Printf("chat: skipping historical attachment #%d: %v", i+1, g.err)
			continue
		}
		m, err := finalizeResolvedMedia(att, i+1, g.src)
		if err != nil {
			if strict {
				return nil, err
			}
			log.Printf("chat: skipping historical attachment #%d: %v", i+1, err)
			continue
		}
		sum := mediaContentDigest(m.MediaType, m.Data)
		if pos, ok := seen[sum]; ok {
			if m.Filename != "" && m.Filename != out[pos].Filename && !containsString(out[pos].Aliases, m.Filename) {
				out[pos].Aliases = append(out[pos].Aliases, m.Filename)
			}
			out[pos].Occurrences++
			continue
		}
		if m.Occurrences == 0 {
			m.Occurrences = 1
		}
		seen[sum] = len(out)
		out = append(out, m)
	}
	return out, nil
}

// attachmentAliasNote carries deduplicated filename aliases and occurrence
// counts in the prompt text. Upstream rejects duplicate fileId entries in one
// message's files array, so aliases must travel in text while the bytes are
// uploaded and referenced exactly once.
func attachmentAliasNote(media []resolvedMedia) string {
	var parts []string
	for _, m := range media {
		var aliases []string
		for _, alias := range m.Aliases {
			alias = strings.TrimSpace(alias)
			if alias != "" && alias != m.Filename && !containsString(aliases, alias) {
				aliases = append(aliases, alias)
			}
		}
		if len(aliases) == 0 && m.Occurrences <= 1 {
			continue
		}
		desc := fmt.Sprintf("%q", m.Filename)
		if len(aliases) > 0 {
			desc += " (same content also referenced as " + fmt.Sprintf("%q", strings.Join(aliases, ", ")) + ")"
		}
		if m.Occurrences > 1 {
			desc += fmt.Sprintf(" — identical content supplied %d times", m.Occurrences)
		}
		parts = append(parts, desc)
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Attachment note: identical attachments were deduplicated; " + strings.Join(parts, "; ") + ".]"
}

// prepareTurnMedia resolves and validates the attachments of the current turn
// before the request takes a pool lease. Local validation errors become HTTP
// 400. Remote fetches and data-URI decoding run with bounded concurrency and a
// shared request budget enforced before allocations; identical content keeps
// filename aliases and occurrence counts while uploading bytes once.
func (s *Server) prepareTurnMedia(ctx context.Context, req *chatRequest) ([]resolvedMedia, error) {
	atts := turnAttachments(req.Messages)
	if len(atts) == 0 {
		return nil, nil
	}
	if len(atts) > maxTurnMediaFiles {
		return nil, invalidMedia("too many attachments in one turn: %d (max %d)", len(atts), maxTurnMediaFiles)
	}
	out, err := resolveMediaBatch(ctx, atts, newMediaBudget(maxTurnMediaTotal), mediaResolveConcurrency, true)
	if err != nil {
		return nil, err
	}
	if totalResolvedBytes(out) > maxTurnMediaTotal {
		return nil, invalidMedia("attached files exceed the %d MB total limit", maxTurnMediaTotal>>20)
	}
	return out, nil
}

// prepareHistoryMedia resolves earlier-turn attachments best-effort for a fresh
// jam (first turn, account rotation, compaction or model/instruction change).
// The current turn's attachments are already resolved and excluded; history
// only gets whatever remains of the per-request memory budget.
func (s *Server) prepareHistoryMedia(ctx context.Context, msgs []chatMessage, exclude []chatImage, current []resolvedMedia) []resolvedMedia {
	excludeKeys := make(map[string]struct{}, len(exclude))
	for _, a := range exclude {
		excludeKeys[attachmentIdentityKey(a)] = struct{}{}
	}
	seen := make(map[string]struct{})
	var atts []chatImage
	for _, m := range msgs {
		if m.Role != "user" && m.Role != "tool" {
			continue
		}
		for _, a := range messageAttachments(m) {
			key := attachmentIdentityKey(a)
			if _, skip := excludeKeys[key]; skip {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			atts = append(atts, a)
		}
	}
	if len(atts) > maxHistoryMediaFiles {
		atts = atts[len(atts)-maxHistoryMediaFiles:]
	}
	if len(atts) == 0 {
		return nil
	}
	remaining := maxTurnMediaTotal - totalResolvedBytes(current)
	if remaining <= 0 {
		return nil
	}
	out, err := resolveMediaBatch(ctx, atts, newMediaBudget(int64(remaining)), 2, false)
	if err != nil {
		log.Printf("chat: historical attachment resolution failed: %v", err)
		return nil
	}
	return out
}

// freshJamMedia returns all attachments that must be attached to a new jam:
// historical attachments first, then the current turn's attachments.
func (s *Server) freshJamMedia(ctx context.Context, req *chatRequest) []resolvedMedia {
	if req == nil {
		return nil
	}
	if !req.historyMediaReady {
		req.historyMediaReady = true
		req.historyMedia = s.prepareHistoryMedia(ctx, req.Messages, turnAttachments(req.Messages), req.turnMedia)
	}
	if len(req.historyMedia) == 0 {
		return req.turnMedia
	}
	out := make([]resolvedMedia, 0, len(req.historyMedia)+len(req.turnMedia))
	out = append(out, req.historyMedia...)
	out = append(out, req.turnMedia...)
	return out
}

type resolvedSource struct {
	Data         []byte
	DeclaredType string
	FallbackType string
	IsRemote     bool
}

func loadAttachmentSource(ctx context.Context, img chatImage, index int, budget *mediaBudget) (resolvedSource, error) {
	rawURL := strings.TrimSpace(img.URL)
	label := "image"
	if img.isFile() {
		label = "file"
	}
	if rawURL == "" {
		return resolvedSource{}, invalidMedia("%s #%d has no URL or data", label, index)
	}
	lowerURL := strings.ToLower(rawURL)
	if strings.HasPrefix(lowerURL, "file_id:") {
		return resolvedSource{}, invalidMedia("%s #%d references a hosted file_id (%s), which the gateway cannot download; send inline base64/data (file_data) or a public URL instead", label, index, strings.TrimSpace(rawURL[len("file_id:"):]))
	}
	if strings.HasPrefix(lowerURL, "unsupported://") {
		return resolvedSource{}, invalidMedia("%s #%d uses an unsupported attachment source %q", label, index, rawURL)
	}
	var (
		data         []byte
		fallbackType string
		isRemote     bool
	)
	switch {
	case strings.HasPrefix(lowerURL, "data:"):
		mt, decoded, err := decodeDataURIWithBudget(rawURL, budget)
		if err != nil {
			return resolvedSource{}, invalidMedia("%s #%d: %v", label, index, err)
		}
		fallbackType = normalizeMimeType(mt)
		data = decoded
	case strings.HasPrefix(lowerURL, "http://"), strings.HasPrefix(lowerURL, "https://"):
		body, contentType, err := fetchMediaURLBudget(ctx, rawURL, budget)
		if err != nil {
			return resolvedSource{}, invalidMedia("%s #%d: %v", label, index, err)
		}
		data = body
		fallbackType = normalizeMimeType(contentType)
		isRemote = true
	default:
		return resolvedSource{}, invalidMedia("%s #%d: unsupported URL scheme (use a data: URI or http(s) URL)", label, index)
	}
	if len(data) == 0 {
		return resolvedSource{}, invalidMedia("%s #%d is empty", label, index)
	}
	if len(data) > maxTurnMediaBytes {
		return resolvedSource{}, invalidMedia("%s #%d is %d MB; limit is %d MB", label, index, len(data)>>20, maxTurnMediaBytes>>20)
	}
	return resolvedSource{
		Data:         data,
		DeclaredType: normalizeMimeType(img.MediaType),
		FallbackType: fallbackType,
		IsRemote:     isRemote,
	}, nil
}

func finalizeResolvedMedia(img chatImage, index int, src resolvedSource) (resolvedMedia, error) {
	filename := strings.TrimSpace(img.Filename)
	if src.IsRemote && filename == "" {
		if u, perr := url.Parse(strings.TrimSpace(img.URL)); perr == nil {
			if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
				filename = base
			}
		}
	}
	if img.isFile() {
		hint := src.DeclaredType
		if hint == "" {
			hint = src.FallbackType
		}
		mediaType := resolveFileMediaType(hint, filename, src.Data)
		if filename == "" {
			filename = fmt.Sprintf("file-%d%s", index, mediaExtension(mediaType))
		}
		filename = sanitizeFilename(filename)
		return resolvedMedia{Filename: filename, MediaType: mediaType, Data: src.Data, Occurrences: 1}, nil
	}
	declared := src.DeclaredType
	if declared == "" {
		declared = src.FallbackType
	}
	mediaType, err := resolveImageMediaType(declared, src.Data)
	if err != nil {
		return resolvedMedia{}, invalidMedia("image #%d: %v", index, err)
	}
	if filename == "" {
		filename = fmt.Sprintf("image-%d%s", index, mediaExtension(mediaType))
	}
	filename = sanitizeFilename(filename)
	return resolvedMedia{Filename: filename, MediaType: mediaType, Data: src.Data, Occurrences: 1}, nil
}

func resolveChatImage(ctx context.Context, img chatImage, index int, budget *mediaBudget) (resolvedMedia, error) {
	if budget == nil {
		budget = newMediaBudget(maxTurnMediaTotal)
	}
	src, err := loadAttachmentSource(ctx, img, index, budget)
	if err != nil {
		return resolvedMedia{}, err
	}
	return finalizeResolvedMedia(img, index, src)
}

func decodeDataURI(uri string) (mediaType string, data []byte, err error) {
	return decodeDataURIWithBudget(uri, newMediaBudget(maxTurnMediaTotal))
}

func decodeDataURIWithBudget(uri string, budget *mediaBudget) (mediaType string, data []byte, err error) {
	if budget == nil {
		budget = newMediaBudget(maxTurnMediaTotal)
	}
	comma := strings.IndexByte(uri, ',')
	if comma < 0 {
		return "", nil, errors.New("malformed data URI")
	}
	meta := uri[len("data:"):comma]
	payload := uri[comma+1:]
	if len(payload) > maxTurnMediaBytes*maxDataURIPayloadMultiplier {
		return "", nil, fmt.Errorf("data URI exceeds %d MB limit", maxTurnMediaBytes>>20)
	}
	isBase64 := false
	parts := strings.Split(meta, ";")
	if len(parts) > 0 {
		mediaType = strings.TrimSpace(parts[0])
	}
	for _, p := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(p), "base64") {
			isBase64 = true
		}
	}
	if isBase64 {
		nonWS := 0
		for i := 0; i < len(payload); i++ {
			switch payload[i] {
			case ' ', '\t', '\r', '\n':
			default:
				nonWS++
			}
		}
		decodedBound := base64.StdEncoding.DecodedLen(nonWS)
		if decodedBound > maxTurnMediaBytes+2 {
			return "", nil, fmt.Errorf("data URI exceeds %d MB limit", maxTurnMediaBytes>>20)
		}
		if rerr := budget.reserve(decodedBound); rerr != nil {
			return "", nil, rerr
		}
		clean := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\r', '\n':
				return -1
			}
			return r
		}, payload)
		data, err = base64.StdEncoding.DecodeString(clean)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(clean, "="))
		}
		if err != nil {
			return "", nil, fmt.Errorf("invalid base64 data URI: %w", err)
		}
		if len(data) > maxTurnMediaBytes {
			return "", nil, fmt.Errorf("data URI exceeds %d MB limit", maxTurnMediaBytes>>20)
		}
		return mediaType, data, nil
	}
	reserve := len(payload)
	if reserve > maxTurnMediaBytes {
		reserve = maxTurnMediaBytes
	}
	if rerr := budget.reserve(reserve); rerr != nil {
		return "", nil, rerr
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return "", nil, fmt.Errorf("invalid percent-encoded data URI: %w", err)
	}
	if len(decoded) > maxTurnMediaBytes {
		return "", nil, fmt.Errorf("data URI exceeds %d MB limit", maxTurnMediaBytes>>20)
	}
	return mediaType, []byte(decoded), nil
}

// blockedMediaCIDRs covers private, loopback, link-local, CGNAT/Tailscale
// (100.64/10), documentation, multicast, benchmark, NAT64 and other
// non-public ranges that net.IP.IsPrivate misses.
var blockedMediaCIDRs = append(
	[]*net.IPNet{
		mustParseMediaCIDR4(0, 0, 0, 0, 8),
		mustParseMediaCIDR4(10, 0, 0, 0, 8),
		mustParseMediaCIDR4(100, 64, 0, 0, 10),
		mustParseMediaCIDR4(127, 0, 0, 0, 8),
		mustParseMediaCIDR4(169, 254, 0, 0, 16),
		mustParseMediaCIDR4(172, 16, 0, 0, 12),
		mustParseMediaCIDR4(192, 0, 0, 0, 24),
		mustParseMediaCIDR4(192, 0, 2, 0, 24),
		mustParseMediaCIDR4(192, 88, 99, 0, 24),
		mustParseMediaCIDR4(192, 168, 0, 0, 16),
		mustParseMediaCIDR4(198, 18, 0, 0, 15),
		mustParseMediaCIDR4(198, 51, 100, 0, 24),
		mustParseMediaCIDR4(203, 0, 113, 0, 24),
		mustParseMediaCIDR4(224, 0, 0, 0, 4),
		mustParseMediaCIDR4(240, 0, 0, 0, 4),
	},
	mustParseMediaCIDRs(
		"::/128",
		"::1/128",
		"::ffff:0:0/96",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
		"100::/64",
		"2001::/32",
		"2001:2::/48",
		"2001:10::/28",
		"2001:db8::/32",
		"2002::/16",
		"fc00::/7",
		"fe80::/10",
		"ff00::/8",
	)...,
)

func mustParseMediaCIDR4(a, b, c, d byte, bits int) *net.IPNet {
	mask := net.CIDRMask(bits, 32)
	return &net.IPNet{IP: net.IPv4(a, b, c, d).To4().Mask(mask), Mask: mask}
}

func mustParseMediaCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, raw := range cidrs {
		_, ipnet, err := net.ParseCIDR(raw)
		if err != nil {
			panic("invalid media block CIDR: " + raw)
		}
		out = append(out, ipnet)
	}
	return out
}

// isPublicMediaIP reports whether ip is a public unicast destination safe to
// fetch caller-supplied media from.
func isPublicMediaIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		for _, cidr := range blockedMediaCIDRs {
			if len(cidr.Mask) == net.IPv4len && cidr.Contains(v4) {
				return false
			}
		}
		return true
	}
	if !ip.IsGlobalUnicast() {
		return false
	}
	for _, cidr := range blockedMediaCIDRs {
		if len(cidr.Mask) == net.IPv6len && cidr.Contains(ip) {
			return false
		}
	}
	return true
}

// mediaHTTP fetches remote attachment URLs from caller-supplied requests.
// Reject private, loopback, CGNAT/Tailscale and link-local targets at dial
// time so an API client cannot turn the gateway into an internal-network
// scanner.
var mediaHTTP = newMediaHTTPClient()

func newMediaHTTPClient() *http.Client {
	tr := netutil.NewTransport(mediaFetchLimit)
	// Fetch directly so the dial-time private-address check sees the real
	// target rather than an outbound proxy.
	tr.Proxy = nil
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("attachment fetch: unresolved address %q", host)
			}
			if !isPublicMediaIP(ip) {
				return fmt.Errorf("attachment fetch: address %s is not a public destination", ip)
			}
			return nil
		},
	}
	tr.DialContext = dialer.DialContext
	return &http.Client{
		Timeout:   mediaFetchTimeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("attachment fetch: too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("attachment fetch: redirect to unsupported scheme")
			}
			return nil
		},
	}
}

// fetchMediaURL fetches raw bytes and the response Content-Type. Type-specific
// validation happens in resolveChatImage so both images and generic files can
// share the SSRF and size guards.
func fetchMediaURL(ctx context.Context, rawURL string) ([]byte, string, error) {
	return fetchMediaURLBudget(ctx, rawURL, newMediaBudget(maxTurnMediaTotal))
}

// fetchMediaURLBudget streams the response in small chunks, charging the
// request-wide memory budget before each chunk is appended so concurrent
// downloads can never exceed the total attachment limit.
func fetchMediaURLBudget(ctx context.Context, rawURL string, budget *mediaBudget) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "capy2api-media-fetch")
	resp, err := mediaHTTP.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, "", fmt.Errorf("fetch attachment: HTTP %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	chunk := make([]byte, 32<<10)
	total := 0
	for {
		n, rerr := resp.Body.Read(chunk)
		if n > 0 {
			if total+n > maxTurnMediaBytes {
				return nil, "", fmt.Errorf("attachment exceeds %d MB limit", maxTurnMediaBytes>>20)
			}
			if berr := budget.reserve(n); berr != nil {
				return nil, "", berr
			}
			buf.Write(chunk[:n])
			total += n
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, "", fmt.Errorf("read attachment: %w", rerr)
		}
	}
	return buf.Bytes(), strings.TrimSpace(resp.Header.Get("Content-Type")), nil
}

// validateRemoteImage verifies both the declared Content-Type and the actual
// bytes for remote image fetches. SVG is supported as an image; other types
// must match their declared image MIME type.
func validateRemoteImage(contentType string, data []byte) (string, error) {
	actual := sniffAttachmentMediaType(data)
	if !strings.HasPrefix(actual, "image/") {
		return "", fmt.Errorf("fetch image: response is not a supported image (%s)", actual)
	}
	declared := normalizeMimeType(contentType)
	if declared != "" && declared != "application/octet-stream" {
		if declared == "image/jpg" {
			declared = "image/jpeg"
		}
		if !strings.HasPrefix(declared, "image/") || !imageTypesCompatible(declared, actual) {
			return "", fmt.Errorf("fetch image: content-type %q does not match image bytes %q", declared, actual)
		}
	}
	return actual, nil
}

func imageTypesCompatible(declared, actual string) bool {
	declared = normalizeMimeType(declared)
	actual = normalizeMimeType(actual)
	if declared == "image/jpg" {
		declared = "image/jpeg"
	}
	if actual == "image/jpg" {
		actual = "image/jpeg"
	}
	if declared == actual {
		return true
	}
	// Some servers label SVG as generic XML; not accepted for image blocks.
	return false
}

func resolveImageMediaType(declared string, data []byte) (string, error) {
	declared = normalizeMimeType(declared)
	actual := sniffAttachmentMediaType(data)
	if !strings.HasPrefix(actual, "image/") {
		return "", fmt.Errorf("bytes are not a valid image (detected %s)", actual)
	}
	if declared == "" || declared == "application/octet-stream" {
		return actual, nil
	}
	if declared == "image/jpg" {
		declared = "image/jpeg"
	}
	if !strings.HasPrefix(declared, "image/") {
		return "", fmt.Errorf("declared media type %q is not an image", declared)
	}
	if !imageTypesCompatible(declared, actual) {
		return "", fmt.Errorf("declared type %q does not match image bytes %q", declared, actual)
	}
	return actual, nil
}

func mediaTypeByExtension(ext string) string {
	switch strings.ToLower(ext) {
	case ".json":
		return "application/json"
	case ".md", ".markdown":
		return "text/markdown"
	case ".csv":
		return "text/csv"
	case ".tsv":
		return "text/tab-separated-values"
	case ".yaml", ".yml":
		return "application/yaml"
	case ".xml":
		return "application/xml"
	case ".html", ".htm":
		return "text/html"
	case ".css":
		return "text/css"
	case ".js", ".mjs":
		return "text/javascript"
	case ".svg":
		return "image/svg+xml"
	case ".txt", ".log":
		return "text/plain"
	}
	if byMime := normalizeMimeType(mime.TypeByExtension(strings.ToLower(ext))); byMime != "" {
		return byMime
	}
	return ""
}

func preferExtensionOverTextSniff(extType string) bool {
	return extType == "application/json" || extType == "application/xml" ||
		extType == "application/yaml" || strings.HasPrefix(extType, "text/")
}

func resolveFileMediaType(declared, filename string, data []byte) string {
	mt := normalizeMimeType(declared)
	if mt != "" && mt != "application/octet-stream" {
		return mt
	}
	sniffed := sniffAttachmentMediaType(data)
	extType := mediaTypeByExtension(path.Ext(filename))
	switch {
	case sniffed == "" || sniffed == "application/octet-stream":
		if extType != "" {
			mt = extType
		} else if sniffed != "" {
			mt = sniffed
		}
	case sniffed == "text/plain":
		// http.DetectContentType labels JSON, Markdown, CSV and similar textual
		// formats as text/plain; the explicit extension mapping restores them.
		if extType != "" && preferExtensionOverTextSniff(extType) {
			mt = extType
		} else {
			mt = sniffed
		}
	default:
		mt = sniffed
	}
	if mt == "" {
		if extType != "" {
			mt = extType
		} else {
			mt = "application/octet-stream"
		}
	}
	return mt
}

// isSVGData reports whether data is well-formed enough to be an SVG document:
// the first XML element must be <svg>. HTML or other markup disguised with an
// image/svg+xml label is rejected.
func isSVGData(data []byte) bool {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 || trimmed[0] != '<' {
		return false
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = false
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return strings.EqualFold(t.Name.Local, "svg")
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return false
			}
		case xml.Comment, xml.ProcInst, xml.Directive:
			continue
		}
	}
}

func sniffAttachmentMediaType(data []byte) string {
	if isSVGData(data) {
		return "image/svg+xml"
	}
	if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		brand := strings.ToLower(string(data[8:12]))
		switch {
		case brand == "avif" || brand == "avis":
			return "image/avif"
		case brand == "heic" || brand == "heix" || brand == "hevc" || brand == "mif1" || brand == "msf1":
			return "image/heic"
		}
	}
	sniffed := strings.TrimSpace(strings.Split(http.DetectContentType(data), ";")[0])
	sniffed = strings.ToLower(sniffed)
	if sniffed == "application/octet" {
		return "application/octet-stream"
	}
	return sniffed
}

func sniffImageMediaType(data []byte) string {
	if mt := sniffAttachmentMediaType(data); strings.HasPrefix(mt, "image/") {
		return mt
	}
	return sniffAttachmentMediaType(data)
}

func isMimeToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case strings.ContainsRune("!#$&^_.+-", r):
		default:
			return false
		}
	}
	return true
}

// normalizeMimeType canonicalizes one MIME type and strips parameters. Invalid
// syntax (including header-injection attempts such as CR/LF) yields "".
func normalizeMimeType(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if parsed, _, err := mime.ParseMediaType(s); err == nil {
		s = parsed
	} else {
		if i := strings.IndexByte(s, ';'); i >= 0 {
			s = strings.TrimSpace(s[:i])
		}
	}
	s = strings.ToLower(s)
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash == len(s)-1 {
		return ""
	}
	major, minor := s[:slash], s[slash+1:]
	if !isMimeToken(major) || !isMimeToken(minor) {
		return ""
	}
	return s
}

func normalizeMediaType(mediaType string, data []byte) string {
	if mt := normalizeMimeType(mediaType); mt != "" && mt != "application/octet-stream" {
		return mt
	}
	if sniffed := sniffAttachmentMediaType(data); sniffed != "" {
		return sniffed
	}
	return "application/octet-stream"
}

func mediaExtension(mediaType string) string {
	switch strings.ToLower(mediaType) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "image/avif":
		return ".avif"
	case "image/heic":
		return ".heic"
	case "application/pdf":
		return ".pdf"
	case "text/html":
		return ".html"
	case "text/plain":
		return ".txt"
	case "application/json":
		return ".json"
	}
	if exts, err := mime.ExtensionsByType(mediaType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	name = path.Base(name)
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	clean = strings.TrimSpace(clean)
	if clean == "." || clean == "/" || clean == ".." || clean == "" {
		clean = "attachment.bin"
	}
	const maxFilenameBytes = 200
	if len(clean) > maxFilenameBytes {
		ext := path.Ext(clean)
		if len(ext) > 20 {
			ext = ""
		}
		keep := maxFilenameBytes - len(ext)
		if keep < 1 {
			keep = 1
		}
		cut := clean[:keep]
		for len(cut) > 0 && !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		clean = cut + ext
	}
	return clean
}

// uploadTurnMedia uploads resolved attachments with the account's org API key
// and returns unique file references expected by send/create endpoints. Uploads
// run with bounded concurrency and identical content is PUT once. Duplicate
// fileId entries are rejected by Capy, so aliases and occurrence counts stay in
// resolvedMedia and are conveyed via attachmentAliasNote instead of repeated
// file descriptors.
func (s *Server) uploadTurnMedia(ctx context.Context, apiKey string, media []resolvedMedia) ([]uploadedTurnFile, error) {
	if len(media) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("attachment upload requires an account with an org API key")
	}
	pub := s.publicClient(apiKey)
	type uploadResult struct {
		file uploadedTurnFile
		err  error
	}
	results := make(map[[32]byte]uploadResult)
	var unique []struct {
		key   [32]byte
		media resolvedMedia
	}
	for _, m := range media {
		sum := mediaContentDigest(m.MediaType, m.Data)
		if _, ok := results[sum]; ok {
			continue
		}
		results[sum] = uploadResult{}
		unique = append(unique, struct {
			key   [32]byte
			media resolvedMedia
		}{key: sum, media: m})
	}
	sem := make(chan struct{}, mediaUploadConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, t := range unique {
		wg.Add(1)
		go func(t struct {
			key   [32]byte
			media resolvedMedia
		}) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				results[t.key] = uploadResult{err: ctx.Err()}
				mu.Unlock()
				return
			}
			if ctx.Err() != nil {
				mu.Lock()
				results[t.key] = uploadResult{err: ctx.Err()}
				mu.Unlock()
				return
			}
			f, err := pub.UploadFile(ctx, t.media.Filename, t.media.MediaType, t.media.Data)
			mu.Lock()
			if err != nil {
				results[t.key] = uploadResult{err: fmt.Errorf("upload %s: %w", t.media.Filename, err)}
			} else {
				results[t.key] = uploadResult{file: uploadedTurnFile{
					FileID: f.FileID, Name: t.media.Filename, MediaType: t.media.MediaType, SizeBytes: int64(len(t.media.Data)),
				}}
			}
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	out := make([]uploadedTurnFile, 0, len(unique))
	seen := make(map[[32]byte]bool, len(unique))
	for _, m := range media {
		sum := mediaContentDigest(m.MediaType, m.Data)
		if seen[sum] {
			continue
		}
		seen[sum] = true
		res := results[sum]
		if res.err != nil {
			return nil, res.err
		}
		if res.file.FileID == "" {
			return nil, fmt.Errorf("upload %s: empty file reference", m.Filename)
		}
		base := res.file
		base.Name = m.Filename
		base.MediaType = m.MediaType
		out = append(out, base)
	}
	return out, nil
}
