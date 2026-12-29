package chat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Mark records that the bytes up to offset End had arrived At after the
// inference request was dispatched. A capture is a byte buffer plus its marks.
type Mark struct {
	End int
	At  time.Duration
}

// Stream is the result of parsing a captured chat completion SSE body.
type Stream struct {
	Answer Answer
	Usage  *Usage
	// Done reports whether the [DONE] marker was seen.
	Done bool
	// TTFT is the arrival time of the first complete event carrying non-empty
	// generated text. Nil for tool-only answers.
	TTFT *time.Duration
	// FirstToolDelta is the arrival time of the first tool-call fragment.
	FirstToolDelta *time.Duration
	Events         int
}

// Complete reports whether the stream ended the way the API defines: a finish
// reason followed by the terminal marker. A length-limited completion is
// complete; a cut connection is not.
func (s *Stream) Complete() bool { return s.Done && s.Answer.FinishReason != "" }

type sseEvent struct {
	data []byte
	end  int // offset just past the terminating blank line
}

// splitEvents applies the SSE framing rules to a whole buffer: lines end with
// CRLF, LF or CR; a blank line dispatches an event; lines starting with a
// colon are comments; several data lines join with a newline. An event that
// is not terminated by a blank line is never dispatched.
func splitEvents(data []byte) []sseEvent {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var (
		events  []sseEvent
		buf     []byte
		hasData bool
	)
	for pos := 0; pos < len(data); {
		i := bytes.IndexAny(data[pos:], "\r\n")
		if i < 0 {
			break // trailing bytes without a line terminator
		}
		line := data[pos : pos+i]
		next := pos + i + 1
		if data[pos+i] == '\r' && next < len(data) && data[next] == '\n' {
			next++
		}
		pos = next
		if len(line) == 0 {
			if hasData {
				events = append(events, sseEvent{data: buf, end: pos})
			}
			buf, hasData = nil, false
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		if string(field) != "data" {
			continue
		}
		if hasData {
			buf = append(buf, '\n')
		}
		buf = append(buf, value...)
		hasData = true
	}
	return events
}

func arrival(marks []Mark, offset int) time.Duration {
	i := sort.Search(len(marks), func(i int) bool { return marks[i].End >= offset })
	if i == len(marks) {
		if len(marks) == 0 {
			return 0
		}
		return marks[len(marks)-1].At
	}
	return marks[i].At
}

type streamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content   *string `json:"content"`
			Refusal   *string `json:"refusal"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
}

// ParseStream assembles a captured SSE body into one answer. Each event is
// timed by the arrival of its terminating delimiter. Stable bytes are never
// repaired: a malformed frame is an error, and an unfinished stream is
// returned with Complete() false.
func ParseStream(data []byte, marks []Mark) (*Stream, error) {
	s := &Stream{}
	var content, refusal bytes.Buffer
	calls := map[int]*ToolCall{}
	maxCall := -1
	for _, ev := range splitEvents(data) {
		if s.Done {
			return nil, fmt.Errorf("%w: event after [DONE]", ErrMalformed)
		}
		s.Events++
		if string(bytes.TrimSpace(ev.data)) == "[DONE]" {
			s.Done = true
			continue
		}
		var chunk streamChunk
		if err := json.Unmarshal(ev.data, &chunk); err != nil {
			return nil, fmt.Errorf("%w: stream event %d: %v", ErrMalformed, s.Events, err)
		}
		if u := chunk.Usage.usage(); u != nil {
			s.Usage = u
		}
		at := arrival(marks, ev.end)
		for _, c := range chunk.Choices {
			if c.Index != 0 {
				return nil, fmt.Errorf("%w: choice index %d", ErrUnsupported, c.Index)
			}
			if c.Delta.Content != nil && *c.Delta.Content != "" {
				if s.TTFT == nil {
					t := at
					s.TTFT = &t
				}
				content.WriteString(*c.Delta.Content)
			}
			if c.Delta.Refusal != nil {
				refusal.WriteString(*c.Delta.Refusal)
			}
			for _, tc := range c.Delta.ToolCalls {
				if s.FirstToolDelta == nil {
					t := at
					s.FirstToolDelta = &t
				}
				if tc.Index < 0 || tc.Index > 255 {
					return nil, fmt.Errorf("%w: tool call index %d", ErrMalformed, tc.Index)
				}
				call := calls[tc.Index]
				if call == nil {
					call = &ToolCall{Type: "function"}
					calls[tc.Index] = call
					maxCall = max(maxCall, tc.Index)
				}
				if tc.ID != "" {
					call.ID = tc.ID
				}
				if tc.Type != "" {
					call.Type = tc.Type
				}
				call.Function.Name += tc.Function.Name
				call.Function.Arguments += tc.Function.Arguments
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				s.Answer.FinishReason = *c.FinishReason
			}
		}
	}
	s.Answer.Content = content.String()
	s.Answer.Refusal = refusal.String()
	for i := 0; i <= maxCall; i++ {
		call, ok := calls[i]
		if !ok {
			return nil, fmt.Errorf("%w: tool call index %d missing", ErrMalformed, i)
		}
		s.Answer.ToolCalls = append(s.Answer.ToolCalls, *call)
	}
	return s, nil
}
