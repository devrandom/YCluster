package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestPrepareStreamUsageBody(t *testing.T) {
	t.Run("injects when absent preserving content", func(t *testing.T) {
		body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"<hello & goodbye>"}],"temperature":0.2}`)
		got := prepareStreamUsageBody(body)
		if !got.ok || !got.injected || got.clientRequested {
			t.Fatalf("result = %+v; want successful injection for non-requesting client", got)
		}
		want := append(append([]byte(nil), body[:len(body)-1]...), []byte(`,"stream_options":{"include_usage":true}}`)...)
		if !bytes.Equal(got.body, want) {
			t.Fatalf("rewritten body changed existing bytes:\n got %s\nwant %s", got.body, want)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(got.body, &obj); err != nil {
			t.Fatal(err)
		}
		var opts struct {
			IncludeUsage bool `json:"include_usage"`
		}
		if err := json.Unmarshal(obj["stream_options"], &opts); err != nil || !opts.IncludeUsage {
			t.Fatalf("stream_options = %s (err %v); want include_usage=true", obj["stream_options"], err)
		}
		var msg string
		var messages []struct {
			Content string `json:"content"`
		}
		_ = json.Unmarshal(obj["messages"], &messages)
		msg = messages[0].Content
		if msg != "<hello & goodbye>" {
			t.Errorf("content = %q; want untouched prompt content", msg)
		}
	})

	t.Run("preserves explicit request and other stream options", func(t *testing.T) {
		body := []byte(`{"model":"m","stream":true,"stream_options":{"include_usage":true,"continuous_usage_stats":false}}`)
		got := prepareStreamUsageBody(body)
		if !got.ok || got.injected || !got.clientRequested {
			t.Fatalf("result = %+v; want client-requested usage without rewrite", got)
		}
		if !bytes.Equal(got.body, body) {
			t.Fatalf("body changed for client-requested usage: %s", got.body)
		}
	})

	t.Run("overrides explicit false and preserves sibling options", func(t *testing.T) {
		body := []byte(`{"model":"m","stream":true,"stream_options":{"include_usage":false,"foo":"bar"}}`)
		got := prepareStreamUsageBody(body)
		if !got.ok || !got.injected || got.clientRequested {
			t.Fatalf("result = %+v; want injection when client set false", got)
		}
		var obj struct {
			StreamOptions map[string]json.RawMessage `json:"stream_options"`
		}
		if err := json.Unmarshal(got.body, &obj); err != nil {
			t.Fatal(err)
		}
		if string(obj.StreamOptions["include_usage"]) != "true" {
			t.Errorf("include_usage = %s; want true", obj.StreamOptions["include_usage"])
		}
		if string(obj.StreamOptions["foo"]) != `"bar"` {
			t.Errorf("foo = %s; want preserved", obj.StreamOptions["foo"])
		}
	})

	t.Run("replaces null and fills empty stream_options", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want string
		}{
			{
				`{"model":"m","stream":true,"stream_options":null}`,
				`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`,
			},
			{
				`{"model":"m","stream":true,"stream_options":{}}`,
				`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`,
			},
		} {
			got := prepareStreamUsageBody([]byte(tc.body))
			if !got.ok || !got.injected || got.clientRequested {
				t.Fatalf("body %q: result = %+v; want injection", tc.body, got)
			}
			if string(got.body) != tc.want {
				t.Fatalf("body %q: got %s; want %s", tc.body, got.body, tc.want)
			}
		}
	})

	t.Run("rejects non-objects and malformed options", func(t *testing.T) {
		for _, body := range []string{
			`[]`,
			`{"stream":true,"stream_options":[]}`,
			`{"stream":true,"stream_options":{"include_usage":"yes"}}`,
			`{"stream":true,"stream_options":{},"stream_options":{}}`,
			`{"stream":true,"stream_options":{"include_usage":false,"include_usage":false}}`,
			`not-json`,
		} {
			if got := prepareStreamUsageBody([]byte(body)); got.ok {
				t.Errorf("body %q unexpectedly prepared: %+v", body, got)
			}
		}
	})
}

func TestJSONUsageScannerCapturesUsageAroundLargeValues(t *testing.T) {
	body := []byte(`{
		"id":"x",
		"choices":[{"message":{"content":"` + strings.Repeat(`{not usage } \" text `, 200) + `"}}],
		"nested":{"usage":{"prompt_tokens":999,"completion_tokens":999}},
		"usage": {
			"prompt_tokens": 100,
			"completion_tokens": 20,
			"total_tokens": 120,
			"prompt_tokens_details":{"cached_tokens":80},
			"completion_tokens_details":{"reasoning_tokens":5}
		},
		"tail":"` + strings.Repeat("z", 5000) + `"
	}`)

	scanner := newJSONUsageScanner()
	for i := 0; i < len(body); i += 7 {
		end := i + 7
		if end > len(body) {
			end = len(body)
		}
		scanner.Write(body[i:end])
	}
	acct, parseErr := scanner.Result()
	if parseErr {
		t.Fatal("scanner reported a parse error")
	}
	if acct == nil {
		t.Fatal("usage was not captured")
	}
	if acct.InputTokens == nil || *acct.InputTokens != 100 ||
		acct.CachedInputTokens == nil || *acct.CachedInputTokens != 80 ||
		acct.OutputTokens == nil || *acct.OutputTokens != 20 ||
		acct.ReasoningOutputTokens == nil || *acct.ReasoningOutputTokens != 5 ||
		acct.TotalTokens == nil || *acct.TotalTokens != 120 {
		t.Fatalf("unexpected accounting: %+v", acct)
	}
}

func TestJSONUsageScannerUsageBeforeChoicesAndEscapedKey(t *testing.T) {
	body := []byte(`{"u\u0073age":{"prompt_tokens":3,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":0}},"choices":["a"]}`)
	scanner := newJSONUsageScanner()
	scanner.Write(body)
	acct, parseErr := scanner.Result()
	if parseErr || acct == nil {
		t.Fatalf("acct=%+v parseErr=%v", acct, parseErr)
	}
	if acct.CachedInputTokens == nil || *acct.CachedInputTokens != 0 {
		t.Fatalf("reported cached zero must stay 0, got %v", acct.CachedInputTokens)
	}
	if acct.ReasoningOutputTokens != nil {
		t.Fatalf("unreported reasoning tokens must stay nil, got %v", *acct.ReasoningOutputTokens)
	}
	if acct.TotalTokens != nil {
		t.Fatalf("unreported total must stay nil, got %v", *acct.TotalTokens)
	}
}

func TestJSONUsageScannerNullAndMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"null usage": `{"id":"x","usage":null,"choices":[]}`,
		"no usage":   `{"id":"x","choices":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			scanner := newJSONUsageScanner()
			scanner.Write([]byte(body))
			acct, parseErr := scanner.Result()
			if acct != nil || parseErr {
				t.Fatalf("acct=%+v parseErr=%v; want neither", acct, parseErr)
			}
		})
	}

	for name, body := range map[string]string{
		"truncated":  `{"usage":{"prompt_tokens":1`,
		"malformed":  `{"usage":`,
		"negative":   `{"usage":{"prompt_tokens":-1,"completion_tokens":2}}`,
		"not object": `[1,2,3]`,
	} {
		t.Run(name, func(t *testing.T) {
			scanner := newJSONUsageScanner()
			scanner.Write([]byte(body))
			acct, parseErr := scanner.Result()
			if acct != nil || !parseErr {
				t.Fatalf("acct=%+v parseErr=%v; want parse error", acct, parseErr)
			}
		})
	}
}

func TestParseBackendUsageResponsesShape(t *testing.T) {
	raw := []byte(`{
		"input_tokens": 12,
		"output_tokens": 7,
		"total_tokens": 19,
		"input_tokens_details": {"cached_tokens": 4},
		"output_tokens_details": {"reasoning_tokens": 3}
	}`)
	acct, ok := parseTokenUsage(raw)
	if !ok {
		t.Fatal("Responses usage shape was rejected")
	}
	if *acct.InputTokens != 12 || *acct.CachedInputTokens != 4 ||
		*acct.OutputTokens != 7 || *acct.ReasoningOutputTokens != 3 ||
		*acct.TotalTokens != 19 {
		t.Fatalf("unexpected accounting: %+v", acct)
	}
}

func TestParseBackendUsageRejectsPartialCoreTokens(t *testing.T) {
	for _, raw := range []string{
		`{"prompt_tokens":3}`,
		`{"completion_tokens":4}`,
		`{"total_tokens":7}`,
	} {
		acct, ok := parseTokenUsage([]byte(raw))
		if ok || acct != nil {
			t.Errorf("usage %s unexpectedly accepted: %+v", raw, acct)
		}
	}
}

func TestSSEUsageReaderSuppressesOnlySyntheticUsageChunk(t *testing.T) {
	content := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	usage := []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
	done := []byte("data: [DONE]\n\n")
	input := append(append(append([]byte{}, content...), usage...), done...)

	reader := newSSEUsageReader(bytes.NewReader(input), true, false)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte{}, content...), done...)
	if !bytes.Equal(got, want) {
		t.Fatalf("forwarded body = %q; want %q", got, want)
	}
	if reader.Usage() == nil || *reader.Usage().InputTokens != 10 || *reader.Usage().OutputTokens != 2 {
		t.Fatalf("usage = %+v; want 10/2", reader.Usage())
	}

	// Without suppression the original bytes, including the usage chunk,
	// must be forwarded verbatim.
	reader = newSSEUsageReader(bytes.NewReader(input), false, false)
	got, err = io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, input) {
		t.Fatalf("unsuppressed body changed:\n got %q\nwant %q", got, input)
	}
}

func TestSSEUsageReaderFramingSplitReadsAndLatestUsage(t *testing.T) {
	input := []byte(": keepalive\r\n\r\n" +
		"event: message\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"a\"}}],\r\ndata: \"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6}}\r\n\r\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":4,\"total_tokens\":9}}\r\n\r\n" +
		"data: [DONE]\r\n\r\n")

	reader := newSSEUsageReader(&oneByteReader{data: input}, true, false)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte(`"choices":[]`)) || bytes.Contains(got, []byte(`"completion_tokens":4`)) {
		t.Fatalf("standalone usage chunk was not suppressed: %q", got)
	}
	if !bytes.Contains(got, []byte(`"completion_tokens":1`)) {
		t.Fatalf("content event carrying a choice was dropped: %q", got)
	}
	if !bytes.Contains(got, []byte("keepalive")) || !bytes.Contains(got, []byte("[DONE]")) {
		t.Fatalf("content framing was lost: %q", got)
	}
	if reader.Usage() == nil || *reader.Usage().OutputTokens != 4 || *reader.Usage().TotalTokens != 9 {
		t.Fatalf("latest usage = %+v; want completion 4, total 9", reader.Usage())
	}
}

func TestSSEUsageReaderResponsesCompletedAndParseError(t *testing.T) {
	input := []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":8,\"input_tokens_details\":{\"cached_tokens\":2},\"output_tokens_details\":{\"reasoning_tokens\":3}}}}\n\n")
	reader := newSSEUsageReader(bytes.NewReader(input), false, true)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, input) {
		t.Fatalf("Responses event changed: %q", got)
	}
	if reader.Usage() == nil || *reader.Usage().InputTokens != 6 || *reader.Usage().OutputTokens != 8 ||
		*reader.Usage().CachedInputTokens != 2 || *reader.Usage().ReasoningOutputTokens != 3 {
		t.Fatalf("Responses usage = %+v", reader.Usage())
	}

	bad := []byte("data: {not-json}\n\ndata: [DONE]\n\n")
	reader = newSSEUsageReader(bytes.NewReader(bad), false, true)
	got, err = io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bad) {
		t.Fatalf("malformed event changed: %q", got)
	}
	if reader.Usage() != nil || !reader.ParseError() {
		t.Fatalf("usage=%+v parseErr=%v; want parseErr", reader.Usage(), reader.ParseError())
	}
}

func TestSSEUsageReaderCapturesUsageWithoutDoneMarker(t *testing.T) {
	content := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	usage := []byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n")
	input := append(append([]byte{}, content...), usage...)

	reader := newSSEUsageReader(bytes.NewReader(input), true, false)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("forwarded body = %q; want %q", got, content)
	}
	if reader.Usage() == nil || *reader.Usage().InputTokens != 4 || *reader.Usage().OutputTokens != 2 {
		t.Fatalf("usage = %+v; want 4/2", reader.Usage())
	}
}

func TestSSEUsageReaderChatIgnoresNestedResponseUsage(t *testing.T) {
	input := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"response\":{\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}}\n\n")
	reader := newSSEUsageReader(bytes.NewReader(input), false, false)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, input) {
		t.Fatalf("body changed: %q", got)
	}
	if reader.Usage() != nil {
		t.Fatalf("chat stream unexpectedly read response.usage: %+v", reader.Usage())
	}
}

type oneByteReader struct{ data []byte }

func (r *oneByteReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = r.data[0]
	r.data = r.data[1:]
	return 1, nil
}

func TestBackendKindNormalization(t *testing.T) {
	cases := map[string]string{
		"vllm":         BackendKindVLLM,
		"VLLM":         BackendKindVLLM,
		"vllm-project": BackendKindVLLM,
		"org/vllm":     BackendKindVLLM,
		"sglang":       BackendKindSGLang,
		"lmsys/sglang": BackendKindSGLang,
		"exo":          BackendKindExo,
		"llamacpp":     BackendKindLlamaCPP,
		"llama.cpp":    BackendKindLlamaCPP,
		"llama-cpp":    BackendKindLlamaCPP,
		"example":      BackendKindUnknown,
		"meta-llama":   BackendKindUnknown,
		"someone-else": BackendKindUnknown,
		"":             BackendKindUnknown,
	}
	for input, want := range cases {
		if got := normalizeBackendKind(input); got != want {
			t.Errorf("normalizeBackendKind(%q) = %q; want %q", input, got, want)
		}
	}
	if got := backendKindFromOwners([]string{"vllm", "vllm"}); got != BackendKindVLLM {
		t.Errorf("consistent owners = %q; want vllm", got)
	}
	if got := backendKindFromOwners([]string{"vllm", "sglang"}); got != BackendKindUnknown {
		t.Errorf("conflicting owners = %q; want unknown", got)
	}
}
