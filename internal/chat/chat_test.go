package chat

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseRequestEligibility(t *testing.T) {
	cases := []struct {
		name, body, reason string
	}{
		{"plain", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, ""},
		{"text parts", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`, ""},
		{"dropped field", `{"model":"m","user":"u1","messages":[{"role":"user","content":"hi"}]}`, ""},
		{"n=1", `{"model":"m","n":1,"messages":[{"role":"user","content":"hi"}]}`, ""},
		{"n=2", `{"model":"m","n":2,"messages":[{"role":"user","content":"hi"}]}`, "multiple_choices"},
		{"image", `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, "multimodal"},
		{"hosted tool", `{"model":"m","tools":[{"type":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`, "unsupported_tool_type"},
		{"extension", `{"model":"m","web_search_options":{},"messages":[{"role":"user","content":"hi"}]}`, "unknown_extension"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, reason, err := ParseRequest([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if reason != tc.reason {
				t.Fatalf("reason = %q, want %q", reason, tc.reason)
			}
		})
	}
	if _, _, err := ParseRequest([]byte(`{"model":"m"}`)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("no messages: err = %v", err)
	}
}

func TestRequestRoundTripDropsUnknownFields(t *testing.T) {
	req, _, err := ParseRequest([]byte(`{"model":"m","user":"alice","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(req)
	if strings.Contains(string(out), "alice") {
		t.Fatalf("user field survived: %s", out)
	}
	if !strings.Contains(string(out), `"content":null`) {
		t.Fatalf("null content not preserved: %s", out)
	}
}

func TestParseResponse(t *testing.T) {
	a, u, err := ParseResponse([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`))
	if err != nil || a.Content != "hello" || a.FinishReason != "stop" || u == nil || u.CompletionTokens != 1 {
		t.Fatalf("got %+v %+v %v", a, u, err)
	}
	if _, _, err := ParseResponse([]byte(`{"choices":[]}`)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	if _, u, _ := ParseResponse([]byte(`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`)); u != nil {
		t.Fatal("usage must stay nil when the upstream did not report it")
	}
}

const sampleStream = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n" +
	": heartbeat\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo \u00e9\"}}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n" +
	"data: [DONE]\n\n"

func TestParseStream(t *testing.T) {
	s, err := ParseStream([]byte(sampleStream), nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Answer.Content != "Hello \u00e9" || !s.Complete() || s.Usage == nil || s.Usage.PromptTokens != 5 {
		t.Fatalf("got %+v", s)
	}
}

// TTFT must come from the read that delivered the end of the first event with
// text, wherever the reads happened to split the bytes.
func TestParseStreamSplitBoundaries(t *testing.T) {
	data := []byte(sampleStream)
	first := strings.Index(sampleStream, `"Hel"`)
	firstEnd := first + strings.Index(sampleStream[first:], "\n\n") + 2
	for split := 1; split < len(data); split++ {
		marks := []Mark{{End: split, At: 10 * time.Millisecond}, {End: len(data), At: 20 * time.Millisecond}}
		s, err := ParseStream(data, marks)
		if err != nil {
			t.Fatalf("split %d: %v", split, err)
		}
		want := 20 * time.Millisecond
		if split >= firstEnd {
			want = 10 * time.Millisecond
		}
		if s.TTFT == nil || *s.TTFT != want {
			t.Fatalf("split %d: TTFT = %v, want %v", split, s.TTFT, want)
		}
	}
}

func TestParseStreamLineEndings(t *testing.T) {
	for _, nl := range []string{"\r\n", "\r", "\n"} {
		data := strings.ReplaceAll(sampleStream, "\n", nl)
		s, err := ParseStream([]byte(data), nil)
		if err != nil || s.Answer.Content != "Hello \u00e9" || !s.Complete() {
			t.Fatalf("%q: %+v %v", nl, s, err)
		}
	}
}

func TestParseStreamMultiLineData(t *testing.T) {
	data := "data: {\"choices\":[{\"index\":0,\ndata: \"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	s, err := ParseStream([]byte(data), nil)
	if err != nil || s.Answer.Content != "x" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestParseStreamToolCalls(t *testing.T) {
	data := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Kyiv\\\"}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	s, err := ParseStream([]byte(data), []Mark{{End: len(data), At: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Answer.ToolCalls) != 1 || s.Answer.ToolCalls[0].Function.Arguments != `{"city":"Kyiv"}` {
		t.Fatalf("tool calls = %+v", s.Answer.ToolCalls)
	}
	if s.TTFT != nil {
		t.Fatal("a tool-only answer has no text TTFT")
	}
	if s.FirstToolDelta == nil {
		t.Fatal("first tool delta not recorded")
	}
}

func TestParseStreamIncompleteAndMalformed(t *testing.T) {
	cut := sampleStream[:strings.Index(sampleStream, `"lo `)]
	s, err := ParseStream([]byte(cut), nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Complete() || s.Answer.Content != "Hel" {
		t.Fatalf("a cut stream must be incomplete and keep only whole events: %+v", s)
	}
	// A length-limited completion is complete.
	limited := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n"
	if s, _ := ParseStream([]byte(limited), nil); !s.Complete() {
		t.Fatal("finish_reason=length with [DONE] is complete")
	}
	if _, err := ParseStream([]byte("data: {not json}\n\n"), nil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v", err)
	}
	two := "data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"x\"}}]}\n\n"
	if _, err := ParseStream([]byte(two), nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

func FuzzParseStream(f *testing.F) {
	f.Add([]byte(sampleStream))
	f.Add([]byte("data: [DONE]\r\n\r\n"))
	f.Add([]byte("\xef\xbb\xbfdata: {}\n\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseStream(data, []Mark{{End: len(data) / 2, At: 1}, {End: len(data), At: 2}})
	})
}
