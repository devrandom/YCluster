package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

const (
	usageVersion = 1

	UsageSourceBackend       = "backend"
	UsageSourceMissing       = "missing"
	UsageSourceNotApplicable = "not_applicable"

	UsageMissingClientDisconnected  = "client_disconnected"
	UsageMissingUpstreamError       = "upstream_error"
	UsageMissingNoUsage             = "no_usage"
	UsageMissingNoUsageChunk        = "no_usage_chunk"
	UsageMissingParseError          = "parse_error"
	UsageMissingUnsupportedEndpoint = "unsupported_endpoint"

	OutcomeCompleted          = "completed"
	OutcomeClientDisconnected = "client_disconnected"
	OutcomeUpstreamError      = "upstream_error"
	OutcomeRejected           = "rejected"

	maxJSONKeyBytes   = 1 << 10
	maxJSONUsageBytes = 64 << 10
	maxSSEEventBytes  = 1 << 20
)

// TokenAccounting is the structured per-request usage record emitted in
// the access log. Pointer fields keep "not reported" (null) distinct from
// a reported zero.
type TokenAccounting struct {
	Version               int     `json:"version"`
	Eligible              bool    `json:"eligible"`
	Source                string  `json:"source"`
	MissingReason         *string `json:"missing_reason"`
	InputTokens           *int64  `json:"input_tokens"`
	CachedInputTokens     *int64  `json:"cached_input_tokens"`
	OutputTokens          *int64  `json:"output_tokens"`
	ReasoningOutputTokens *int64  `json:"reasoning_output_tokens"`
	TotalTokens           *int64  `json:"total_tokens"`
}

func int64Ptr(v int64) *int64 { return &v }

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	return int64Ptr(*v)
}

func newBackendAccounting(u *backendTokenUsage) *TokenAccounting {
	out := &TokenAccounting{
		Version:               usageVersion,
		Eligible:              true,
		Source:                UsageSourceBackend,
		InputTokens:           cloneInt64Ptr(u.InputTokens),
		CachedInputTokens:     cloneInt64Ptr(u.CachedInputTokens),
		OutputTokens:          cloneInt64Ptr(u.OutputTokens),
		ReasoningOutputTokens: cloneInt64Ptr(u.ReasoningOutputTokens),
		TotalTokens:           cloneInt64Ptr(u.TotalTokens),
	}
	return out
}

func newMissingAccounting(reason string) *TokenAccounting {
	if reason == "" {
		reason = UsageMissingUpstreamError
	}
	return &TokenAccounting{
		Version:       usageVersion,
		Eligible:      true,
		Source:        UsageSourceMissing,
		MissingReason: &reason,
	}
}

// backendTokenUsage is the normalized token breakdown returned by
// parseBackendUsage. Optional fields are pointers so an omitted field is
// distinguishable from a reported zero.
type backendTokenUsage struct {
	InputTokens           *int64
	CachedInputTokens     *int64
	OutputTokens          *int64
	ReasoningOutputTokens *int64
	TotalTokens           *int64
}

// backendTokenUsageRaw is the union of the OpenAI prompt/completion and
// Responses input/output usage shapes as reported by backends.
type backendTokenUsageRaw struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`
	ReasoningTokens  *int64 `json:"reasoning_tokens"`
	PromptDetails    *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	CompletionDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	OutputDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func validTokenPtr(v *int64) bool { return v == nil || *v >= 0 }

// parseBackendUsage normalizes one backend usage object. It returns
// ok=false for malformed or negative values or for an object missing either
// core token component; optional detail subsets may still be absent.
func parseBackendUsage(raw []byte) (*backendTokenUsage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 || jsonIsNull(raw) {
		return nil, false
	}
	var u backendTokenUsageRaw
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, false
	}
	input := u.PromptTokens
	if input == nil {
		input = u.InputTokens
	}
	output := u.CompletionTokens
	if output == nil {
		output = u.OutputTokens
	}
	var cached *int64
	if u.PromptDetails != nil {
		cached = u.PromptDetails.CachedTokens
	}
	if cached == nil && u.InputDetails != nil {
		cached = u.InputDetails.CachedTokens
	}
	var reasoning *int64
	if u.CompletionDetails != nil {
		reasoning = u.CompletionDetails.ReasoningTokens
	}
	if reasoning == nil && u.OutputDetails != nil {
		reasoning = u.OutputDetails.ReasoningTokens
	}
	if reasoning == nil {
		reasoning = u.ReasoningTokens
	}
	for _, v := range []*int64{input, output, cached, reasoning, u.TotalTokens} {
		if !validTokenPtr(v) {
			return nil, false
		}
	}
	if input == nil || output == nil {
		return nil, false
	}
	return &backendTokenUsage{
		InputTokens:           input,
		CachedInputTokens:     cached,
		OutputTokens:          output,
		ReasoningOutputTokens: reasoning,
		TotalTokens:           u.TotalTokens,
	}, true
}

func parseTokenUsage(raw []byte) (*TokenAccounting, bool) {
	u, ok := parseBackendUsage(raw)
	if !ok {
		return nil, false
	}
	return newBackendAccounting(u), true
}

func jsonIsNull(raw []byte) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// usagePlan describes what the accounting layer may do for one request.
// It is built once after routing; multipart, non-JSON, and non-generation
// requests leave Eligible false and never have their bodies inspected or
// rewritten.
type usagePlan struct {
	endpoint             string
	eligible             bool
	stream               bool
	injectionReady       bool
	injectionOK          bool
	injected             bool
	clientRequestedUsage bool
	injectBody           []byte
}

func isGenerationEndpoint(path string) bool {
	switch path {
	case "/v1/chat/completions", "/v1/completions", "/v1/responses":
		return true
	default:
		return false
	}
}

func isStreamUsageInjectionEndpoint(path string) bool {
	return path == "/v1/chat/completions" || path == "/v1/completions"
}

func isJSONMediaType(mt string) bool {
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

func requestMediaType(r *http.Request) string {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(mt))
}

func responseMediaType(resp *http.Response) string {
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(mt))
}

func buildUsagePlan(r *http.Request, route *RouteResult, endpoint string) *usagePlan {
	plan := &usagePlan{endpoint: endpoint}
	if route != nil {
		plan.stream = route.Stream
	}
	if r.Method != http.MethodPost || !isGenerationEndpoint(endpoint) || !isJSONMediaType(requestMediaType(r)) {
		return plan
	}
	plan.eligible = true
	return plan
}

// prepareInjection parses the original body at most once, and only when a
// vLLM or SGLang backend is about to be attempted. A request routed only to
// llama.cpp or another backend does not pay for a second body copy.
func (p *usagePlan) prepareInjection(body []byte) bool {
	if p == nil {
		return false
	}
	if p.injectionReady {
		return p.injectionOK
	}
	p.injectionReady = true
	if len(body) == 0 || !p.eligible || !p.stream || !isStreamUsageInjectionEndpoint(p.endpoint) {
		return false
	}
	prep := prepareStreamUsageBody(body)
	if !prep.ok {
		return false
	}
	p.injectionOK = true
	p.clientRequestedUsage = prep.clientRequested
	p.injected = prep.injected
	if prep.injected {
		p.injectBody = prep.body
	}
	return true
}

type streamUsageBodyResult struct {
	body            []byte
	clientRequested bool
	injected        bool
	ok              bool
}

// prepareStreamUsageBody sets stream_options.include_usage=true while
// preserving all other request fields. The body is only re-encoded when
// injection is actually needed.
func prepareStreamUsageBody(body []byte) streamUsageBodyResult {
	if !json.Valid(body) {
		return streamUsageBodyResult{}
	}
	topStart := skipJSONSpace(body, 0)
	if topStart >= len(body) || body[topStart] != '{' {
		return streamUsageBodyResult{}
	}

	var (
		streamStart   int
		streamEnd     int
		streamSeen    bool
		duplicateTop  bool
		topClose      int
		topHasMembers bool
	)
	var scanOK bool
	topClose, topHasMembers, scanOK = scanJSONObject(body, topStart, func(key string, keyOK bool, _, _, valueStart, valueEnd int) {
		if !keyOK || key != "stream_options" {
			return
		}
		if streamSeen {
			duplicateTop = true
			return
		}
		streamSeen = true
		streamStart, streamEnd = valueStart, valueEnd
	})
	if !scanOK || duplicateTop {
		return streamUsageBodyResult{}
	}

	if !streamSeen {
		insert := []byte(`"stream_options":{"include_usage":true}`)
		if topHasMembers {
			insert = append([]byte{','}, insert...)
		}
		return streamUsageBodyResult{
			body:     insertJSONAt(body, topClose, insert),
			injected: true,
			ok:       true,
		}
	}

	switch {
	case bytes.Equal(body[streamStart:streamEnd], []byte("null")):
		return streamUsageBodyResult{
			body:     replaceJSONSpan(body, streamStart, streamEnd, []byte(`{"include_usage":true}`)),
			injected: true,
			ok:       true,
		}
	case body[streamStart] == '{':
		var (
			includeStart  int
			includeEnd    int
			includeSeen   bool
			duplicateIncl bool
		)
		optClose, optHasMembers, ok := scanJSONObject(body, streamStart, func(key string, keyOK bool, _, _, valueStart, valueEnd int) {
			if !keyOK || key != "include_usage" {
				return
			}
			if includeSeen {
				duplicateIncl = true
				return
			}
			includeSeen = true
			includeStart, includeEnd = valueStart, valueEnd
		})
		if !ok || duplicateIncl {
			return streamUsageBodyResult{}
		}
		if includeSeen {
			value := body[includeStart:includeEnd]
			switch {
			case bytes.Equal(value, []byte("true")):
				return streamUsageBodyResult{body: body, clientRequested: true, ok: true}
			case bytes.Equal(value, []byte("false")), bytes.Equal(value, []byte("null")):
				return streamUsageBodyResult{
					body:     replaceJSONSpan(body, includeStart, includeEnd, []byte("true")),
					injected: true,
					ok:       true,
				}
			default:
				return streamUsageBodyResult{}
			}
		}
		insert := []byte(`"include_usage":true`)
		if optHasMembers {
			insert = append([]byte{','}, insert...)
		}
		return streamUsageBodyResult{
			body:     insertJSONAt(body, optClose, insert),
			injected: true,
			ok:       true,
		}
	default:
		return streamUsageBodyResult{}
	}
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) && isJSONSpace(data[i]) {
		i++
	}
	return i
}

func skipJSONString(data []byte, i int) (int, bool) {
	if i >= len(data) || data[i] != '"' {
		return 0, false
	}
	for i++; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
			if i >= len(data) {
				return 0, false
			}
		case '"':
			return i + 1, true
		}
	}
	return 0, false
}

func skipJSONValue(data []byte, i int) (int, bool) {
	if i >= len(data) {
		return 0, false
	}
	switch data[i] {
	case '"':
		return skipJSONString(data, i)
	case '{', '[':
		depth := 0
		for i < len(data) {
			switch data[i] {
			case '"':
				end, ok := skipJSONString(data, i)
				if !ok {
					return 0, false
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				i++
				if depth == 0 {
					return i, true
				}
				continue
			}
			i++
		}
		return 0, false
	default:
		for i < len(data) && !isJSONSpace(data[i]) && data[i] != ',' && data[i] != '}' && data[i] != ']' {
			i++
		}
		return i, true
	}
}

func decodeJSONKey(data []byte, start, end int) (string, bool) {
	if end-start > maxJSONKeyBytes+2 {
		return "", false
	}
	var key string
	if err := json.Unmarshal(data[start:end], &key); err != nil {
		return "", false
	}
	return key, true
}

func scanJSONObject(data []byte, open int, visit func(key string, keyOK bool, keyStart, keyEnd, valueStart, valueEnd int)) (int, bool, bool) {
	if open >= len(data) || data[open] != '{' {
		return 0, false, false
	}
	i := open + 1
	hasMembers := false
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return 0, false, false
		}
		if data[i] == '}' {
			return i, hasMembers, true
		}
		hasMembers = true
		keyStart := i
		keyEnd, ok := skipJSONString(data, i)
		if !ok {
			return 0, false, false
		}
		key, keyOK := decodeJSONKey(data, keyStart, keyEnd)
		i = skipJSONSpace(data, keyEnd)
		if i >= len(data) || data[i] != ':' {
			return 0, false, false
		}
		i = skipJSONSpace(data, i+1)
		valueStart := i
		valueEnd, ok := skipJSONValue(data, i)
		if !ok {
			return 0, false, false
		}
		if visit != nil {
			visit(key, keyOK, keyStart, keyEnd, valueStart, valueEnd)
		}
		i = skipJSONSpace(data, valueEnd)
		if i >= len(data) {
			return 0, false, false
		}
		switch data[i] {
		case ',':
			i++
		case '}':
			return i, hasMembers, true
		default:
			return 0, false, false
		}
	}
}

func replaceJSONSpan(data []byte, start, end int, replacement []byte) []byte {
	out := make([]byte, 0, len(data)-(end-start)+len(replacement))
	out = append(out, data[:start]...)
	out = append(out, replacement...)
	out = append(out, data[end:]...)
	return out
}

func insertJSONAt(data []byte, pos int, insert []byte) []byte {
	out := make([]byte, 0, len(data)+len(insert))
	out = append(out, data[:pos]...)
	out = append(out, insert...)
	out = append(out, data[pos:]...)
	return out
}

type jsonScanState int

const (
	scanStart jsonScanState = iota
	scanKeyOrEnd
	scanKeyString
	scanColon
	scanValueStart
	scanValueString
	scanValueContainer
	scanValueScalar
	scanAfterValue
	scanDone
)

// jsonUsageScanner incrementally walks a top-level JSON object and captures
// only the value of the "usage" key. Other values (including large message
// content) are skipped without buffering.
type jsonUsageScanner struct {
	state         jsonScanState
	err           error
	sawBytes      bool
	keyBuf        []byte
	keyOverflow   bool
	keyEscaped    bool
	currentKey    string
	capture       bool
	valueBuf      []byte
	valueOverflow bool
	depth         int
	inString      bool
	strEscaped    bool
	usage         *TokenAccounting
	validUsage    bool
	invalidUsage  bool
}

func newJSONUsageScanner() *jsonUsageScanner {
	return &jsonUsageScanner{state: scanStart}
}

func isJSONSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

func (s *jsonUsageScanner) Write(p []byte) {
	if len(p) == 0 || s.state == scanDone || s.err != nil {
		return
	}
	s.sawBytes = true
	for _, b := range p {
		s.step(b)
		if s.state == scanDone || s.err != nil {
			return
		}
	}
}

func (s *jsonUsageScanner) appendKey(b byte) {
	if s.keyOverflow {
		return
	}
	if len(s.keyBuf) >= maxJSONKeyBytes {
		s.keyOverflow = true
		s.keyBuf = nil
		return
	}
	s.keyBuf = append(s.keyBuf, b)
}

func (s *jsonUsageScanner) captureByte(b byte) {
	if !s.capture || s.valueOverflow {
		return
	}
	if len(s.valueBuf) >= maxJSONUsageBytes {
		s.valueOverflow = true
		s.valueBuf = nil
		return
	}
	s.valueBuf = append(s.valueBuf, b)
}

func (s *jsonUsageScanner) finishValue() {
	if s.capture {
		if s.valueOverflow || len(s.valueBuf) == 0 {
			s.invalidUsage = true
		} else if jsonIsNull(s.valueBuf) {
			// Explicit null is the backend saying "no usage object",
			// not malformed JSON.
		} else if acct, ok := parseTokenUsage(s.valueBuf); ok {
			s.usage = acct
			s.validUsage = true
			s.invalidUsage = false
		} else {
			s.invalidUsage = true
		}
	}
	s.capture = false
	s.valueOverflow = false
	s.inString = false
	s.strEscaped = false
	s.depth = 0
	s.state = scanAfterValue
}

func (s *jsonUsageScanner) step(b byte) {
	switch s.state {
	case scanStart:
		if isJSONSpace(b) {
			return
		}
		if b != '{' {
			s.err = fmt.Errorf("expected JSON object")
			return
		}
		s.state = scanKeyOrEnd
	case scanKeyOrEnd:
		if isJSONSpace(b) {
			return
		}
		if b == '}' {
			s.state = scanDone
			return
		}
		if b != '"' {
			s.err = fmt.Errorf("expected object key")
			return
		}
		s.keyBuf = append(s.keyBuf[:0], b)
		s.keyOverflow = false
		s.keyEscaped = false
		s.state = scanKeyString
	case scanKeyString:
		if s.keyEscaped {
			s.keyEscaped = false
			s.appendKey(b)
			return
		}
		if b == '\\' {
			s.keyEscaped = true
			s.appendKey(b)
			return
		}
		s.appendKey(b)
		if b != '"' {
			return
		}
		if s.keyOverflow {
			s.currentKey = ""
		} else {
			var key string
			if err := json.Unmarshal(s.keyBuf, &key); err != nil {
				s.err = fmt.Errorf("parse object key: %w", err)
				return
			}
			s.currentKey = key
		}
		s.state = scanColon
	case scanColon:
		if isJSONSpace(b) {
			return
		}
		if b != ':' {
			s.err = fmt.Errorf("expected ':' after object key")
			return
		}
		s.state = scanValueStart
	case scanValueStart:
		if isJSONSpace(b) {
			return
		}
		s.capture = s.currentKey == "usage"
		if s.capture {
			s.valueBuf = s.valueBuf[:0]
			s.valueOverflow = false
		}
		switch b {
		case '"':
			s.captureByte(b)
			s.inString = true
			s.strEscaped = false
			s.state = scanValueString
		case '{', '[':
			s.captureByte(b)
			s.depth = 1
			s.inString = false
			s.strEscaped = false
			s.state = scanValueContainer
		case '}', ']', ',', ':':
			s.err = fmt.Errorf("expected JSON value")
		default:
			s.captureByte(b)
			s.state = scanValueScalar
		}
	case scanValueString:
		s.captureByte(b)
		if s.strEscaped {
			s.strEscaped = false
			return
		}
		if b == '\\' {
			s.strEscaped = true
			return
		}
		if b == '"' {
			s.finishValue()
		}
	case scanValueContainer:
		s.captureByte(b)
		if s.inString {
			if s.strEscaped {
				s.strEscaped = false
				return
			}
			if b == '\\' {
				s.strEscaped = true
				return
			}
			if b == '"' {
				s.inString = false
			}
			return
		}
		switch b {
		case '"':
			s.inString = true
			s.strEscaped = false
		case '{', '[':
			s.depth++
		case '}', ']':
			s.depth--
			if s.depth <= 0 {
				s.finishValue()
			}
		}
	case scanValueScalar:
		if isJSONSpace(b) {
			s.finishValue()
			return
		}
		if b == ',' {
			s.finishValue()
			s.state = scanKeyOrEnd
			return
		}
		if b == '}' {
			s.finishValue()
			s.state = scanDone
			return
		}
		s.captureByte(b)
	case scanAfterValue:
		if isJSONSpace(b) {
			return
		}
		if b == ',' {
			s.state = scanKeyOrEnd
			return
		}
		if b == '}' {
			s.state = scanDone
			return
		}
		s.err = fmt.Errorf("expected ',' or '}' after value")
	}
}

// Result returns the captured usage and whether the response had a
// malformed/incomplete JSON object when no valid usage was found.
func (s *jsonUsageScanner) Result() (*TokenAccounting, bool) {
	if s.validUsage {
		return s.usage, false
	}
	if !s.sawBytes {
		return nil, false
	}
	if s.err != nil || s.invalidUsage || s.state != scanDone {
		return nil, true
	}
	return nil, false
}

type usageTapReader struct {
	inner   io.Reader
	onBytes func([]byte)
}

func (r *usageTapReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.onBytes(p[:n])
	}
	return n, err
}

func parseSSEData(raw []byte) (string, bool) {
	var dataLines []string
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field := string(line)
		var value []byte
		if colon := bytes.IndexByte(line, ':'); colon >= 0 {
			field = string(line[:colon])
			value = line[colon+1:]
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
		}
		if field == "data" {
			dataLines = append(dataLines, string(value))
		}
	}
	if len(dataLines) == 0 {
		return "", false
	}
	return strings.Join(dataLines, "\n"), true
}

func jsonChoicesEmpty(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || jsonIsNull(b) {
		return true
	}
	var choices []json.RawMessage
	if err := json.Unmarshal(b, &choices); err != nil {
		return false
	}
	return len(choices) == 0
}

func parseSSEEventUsage(raw []byte, allowResponseUsage bool) (acct *TokenAccounting, usageOnly, hasUsage, parseErr bool) {
	data, ok := parseSSEData(raw)
	if !ok {
		return nil, false, false, false
	}
	if strings.TrimSpace(data) == "[DONE]" {
		return nil, false, false, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &obj); err != nil || obj == nil {
		return nil, false, false, true
	}
	var usageRaw json.RawMessage
	if rawUsage, ok := obj["usage"]; ok && !jsonIsNull(rawUsage) {
		usageRaw = rawUsage
		hasUsage = true
	} else if allowResponseUsage {
		eventType := ""
		if rawType, ok := obj["type"]; ok {
			_ = json.Unmarshal(rawType, &eventType)
		}
		if eventType == "" || eventType == "response.completed" {
			var resp struct {
				Usage json.RawMessage `json:"usage"`
			}
			if rawResp, ok := obj["response"]; ok && !jsonIsNull(rawResp) {
				if err := json.Unmarshal(rawResp, &resp); err == nil && len(resp.Usage) > 0 && !jsonIsNull(resp.Usage) {
					usageRaw = resp.Usage
					hasUsage = true
				}
			}
		}
	}
	if !hasUsage {
		return nil, false, false, false
	}
	acct, ok = parseTokenUsage(usageRaw)
	if !ok {
		return nil, false, true, true
	}
	choicesRaw, hasChoices := obj["choices"]
	usageOnly = !hasChoices || jsonChoicesEmpty(choicesRaw)
	return acct, usageOnly, true, false
}

func findSSEEventEnd(buf []byte) int {
	lineStart := 0
	for i, b := range buf {
		if b != '\n' {
			continue
		}
		line := buf[lineStart:i]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			return i + 1
		}
		lineStart = i + 1
	}
	return -1
}

// sseUsageReader forwards SSE events unchanged while capturing usage from
// their JSON data payloads. When suppressUsageOnly is true it drops the
// synthetic usage-only chunk added by an injected include_usage option.
type sseUsageReader struct {
	inner              io.Reader
	suppressUsageOnly  bool
	allowResponseUsage bool
	maxEventBytes      int

	readBuf  []byte
	buf      []byte
	out      []byte
	eof      bool
	readErr  error
	disabled bool

	usage      *TokenAccounting
	parseErr   bool
	suppressed bool
}

func newSSEUsageReader(inner io.Reader, suppressUsageOnly, allowResponseUsage bool) *sseUsageReader {
	return &sseUsageReader{
		inner:              inner,
		suppressUsageOnly:  suppressUsageOnly,
		allowResponseUsage: allowResponseUsage,
		maxEventBytes:      maxSSEEventBytes,
	}
}

func (r *sseUsageReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.readBuf == nil {
		r.readBuf = make([]byte, 32*1024)
	}
	for {
		if len(r.out) > 0 {
			n := copy(p, r.out)
			r.out = r.out[n:]
			return n, nil
		}
		if r.eof {
			if len(r.buf) > 0 {
				r.out = r.buf
				r.buf = nil
				continue
			}
			if r.readErr != nil {
				err := r.readErr
				r.readErr = nil
				return 0, err
			}
			return 0, io.EOF
		}
		n, err := r.inner.Read(r.readBuf)
		if n > 0 {
			chunk := r.readBuf[:n]
			if r.disabled {
				r.out = append(r.out, chunk...)
			} else {
				r.buf = append(r.buf, chunk...)
				for {
					end := findSSEEventEnd(r.buf)
					if end < 0 {
						break
					}
					event := r.buf[:end]
					acct, usageOnly, hasUsage, parseErr := parseSSEEventUsage(event, r.allowResponseUsage)
					if acct != nil {
						r.usage = acct
					}
					if parseErr {
						r.parseErr = true
					}
					if r.suppressUsageOnly && hasUsage && usageOnly {
						r.suppressed = true
						r.buf = r.buf[end:]
						continue
					}
					r.out = append(r.out, event...)
					r.buf = r.buf[end:]
				}
				if len(r.buf) > r.maxEventBytes {
					r.disabled = true
					r.parseErr = true
					r.out = append(r.out, r.buf...)
					r.buf = nil
				}
			}
		}
		if err != nil {
			r.eof = true
			if err != io.EOF {
				r.readErr = err
			}
		}
	}
}

func (r *sseUsageReader) Usage() *TokenAccounting { return r.usage }
func (r *sseUsageReader) ParseError() bool        { return r.parseErr }
