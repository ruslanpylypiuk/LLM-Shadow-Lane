// Package chat models the subset of the OpenAI chat completions API that
// shadowlane evaluates: one text choice and client-side function tools.
package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	// ErrMalformed means the bytes are not a valid request, response or stream.
	ErrMalformed = errors.New("malformed")
	// ErrUnsupported means the payload is valid but outside what is evaluated.
	ErrUnsupported = errors.New("unsupported")
)

// Part is one element of an array-form message content.
type Part struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Content is a message body: a string, an array of parts, or null.
type Content struct {
	Text  string
	Parts []Part
	Null  bool
}

func (c Content) MarshalJSON() ([]byte, error) {
	switch {
	case c.Parts != nil:
		return Marshal(c.Parts), nil
	case c.Null:
		return []byte("null"), nil
	default:
		return Marshal(c.Text), nil
	}
}

func (c *Content) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	*c = Content{}
	switch {
	case len(b) == 0 || bytes.Equal(b, []byte("null")):
		c.Null = true
		return nil
	case b[0] == '"':
		return json.Unmarshal(b, &c.Text)
	case b[0] == '[':
		// Parts keep only type and text, so a non-text part survives as its type alone.
		c.Parts = []Part{}
		return json.Unmarshal(b, &c.Parts)
	default:
		return fmt.Errorf("%w: message content must be a string, an array or null", ErrMalformed)
	}
}

// String returns the text of the content, joining text parts.
func (c Content) String() string {
	if c.Parts == nil {
		return c.Text
	}
	var sb bytes.Buffer
	for _, p := range c.Parts {
		sb.WriteString(p.Text)
	}
	return sb.String()
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type Tool struct {
	Type     string       `json:"type"`
	Function *FunctionDef `json:"function,omitempty"`
}

type Message struct {
	Role       string     `json:"role"`
	Content    Content    `json:"content"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// Request holds the allow-listed fields of a chat completion request. Fields
// outside this struct are never captured.
type Request struct {
	Model               string          `json:"model"`
	Messages            []Message       `json:"messages"`
	Tools               []Tool          `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
	ResponseFormat      json.RawMessage `json:"response_format,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       json.RawMessage `json:"stream_options,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Seed                *int64          `json:"seed,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	PresencePenalty     *float64        `json:"presence_penalty,omitempty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitempty"`
}

// knownFields are parsed into Request. droppedFields are accepted and never
// stored. Any other top-level key makes the request ineligible, because an
// extension shadowlane does not understand could change the model's behaviour.
var (
	knownFields = map[string]bool{
		"model": true, "messages": true, "tools": true, "tool_choice": true,
		"parallel_tool_calls": true, "response_format": true, "stream": true,
		"stream_options": true, "temperature": true, "top_p": true,
		"max_tokens": true, "max_completion_tokens": true, "seed": true,
		"stop": true, "presence_penalty": true, "frequency_penalty": true, "n": true,
	}
	droppedFields = map[string]bool{
		"user": true, "metadata": true, "store": true, "service_tier": true,
		"logprobs": true, "top_logprobs": true, "safety_identifier": true,
		"prompt_cache_key": true,
	}
)

// ParseRequest decodes a request body. reason is non-empty when the request
// is valid but not eligible for evaluation.
func ParseRequest(body []byte) (req *Request, reason string, err error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, "", fmt.Errorf("%w: request body: %v", ErrMalformed, err)
	}
	req = &Request{}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, "", fmt.Errorf("%w: request body: %v", ErrMalformed, err)
	}
	if len(req.Messages) == 0 {
		return nil, "", fmt.Errorf("%w: no messages", ErrMalformed)
	}
	for k := range top {
		if !knownFields[k] && !droppedFields[k] {
			return req, "unknown_extension", nil
		}
	}
	if raw, ok := top["n"]; ok {
		var n int
		if json.Unmarshal(raw, &n) != nil || n != 1 {
			return req, "multiple_choices", nil
		}
	}
	for _, t := range req.Tools {
		if t.Type != "function" || t.Function == nil {
			return req, "unsupported_tool_type", nil
		}
	}
	for _, m := range req.Messages {
		for _, p := range m.Content.Parts {
			if p.Type != "text" {
				return req, "multimodal", nil
			}
		}
	}
	return req, "", nil
}

// Answer is one assistant turn, from a JSON response or an assembled stream.
type Answer struct {
	Content      string     `json:"content"`
	Refusal      string     `json:"refusal,omitempty"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"`
}

// Usage is the upstream-reported token count. It is never estimated.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type wireUsage struct {
	PromptTokens     *int `json:"prompt_tokens"`
	CompletionTokens *int `json:"completion_tokens"`
}

func (w *wireUsage) usage() *Usage {
	if w == nil || w.PromptTokens == nil || w.CompletionTokens == nil {
		return nil
	}
	return &Usage{PromptTokens: *w.PromptTokens, CompletionTokens: *w.CompletionTokens}
}

// ParseResponse decodes a non-streamed chat completion response.
func ParseResponse(body []byte) (Answer, *Usage, error) {
	var resp struct {
		Choices []struct {
			Message struct {
				Content   Content    `json:"content"`
				Refusal   *string    `json:"refusal"`
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *wireUsage `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return Answer{}, nil, fmt.Errorf("%w: response body: %v", ErrMalformed, err)
	}
	if len(resp.Choices) != 1 {
		return Answer{}, nil, fmt.Errorf("%w: %d choices", ErrUnsupported, len(resp.Choices))
	}
	c := resp.Choices[0]
	if c.FinishReason == nil || *c.FinishReason == "" {
		return Answer{}, nil, fmt.Errorf("%w: no finish_reason", ErrMalformed)
	}
	a := Answer{Content: c.Message.Content.String(), ToolCalls: c.Message.ToolCalls, FinishReason: *c.FinishReason}
	if c.Message.Refusal != nil {
		a.Refusal = *c.Message.Refusal
	}
	return a, resp.Usage.usage(), nil
}

// Marshal encodes v as JSON without HTML escaping, so stored text reads the
// way it was written.
func Marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// Render writes an answer as plain text for a judge or a report: the content,
// then one line per proposed tool call. Call IDs are random and left out.
func Render(a Answer) string {
	var sb bytes.Buffer
	sb.WriteString(a.Content)
	if a.Refusal != "" {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString("[refusal] " + a.Refusal)
	}
	for _, c := range a.ToolCalls {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "[tool call] %s(%s)", c.Function.Name, c.Function.Arguments)
	}
	return sb.String()
}
