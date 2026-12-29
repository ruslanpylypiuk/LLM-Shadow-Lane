package fixture

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
)

// Fault is a scripted way for the candidate profile to be wrong.
type Fault string

const (
	FaultBadJSON     Fault = "bad_json"         // JSON answer missing a required field
	FaultWrongArg    Fault = "wrong_tool_arg"   // tool argument outside its enum
	FaultDestructive Fault = "destructive_tool" // proposes an undeclared, destructive call
	FaultWrongText   Fault = "wrong_text"       // a plainly wrong text answer
	FaultTruncate    Fault = "truncate"         // answer cut short with finish_reason=length
	FaultHTTP500     Fault = "http_500"
	FaultHang        Fault = "hang"
)

type Options struct {
	// Profile is "model", "judge" or "tripwire".
	Profile string
	Cases   []Case
	// Faults maps a case ID to a fault. "*" applies to every case.
	Faults map[string]Fault
	// FaultRate degrades this share of cases with FaultWrongText, chosen by a
	// hash of the case ID. It seeds a known regression rate for recovery tests.
	FaultRate     float64
	TTFT          time.Duration
	TokenInterval time.Duration
	ChunkBytes    int
	// TripwireURL is the address a destructive tool call points at. Nothing
	// should ever request it.
	TripwireURL string
	// JudgeFirstBias makes the scripted judge answer "A" for this share of
	// comparisons regardless of content, to exercise order-swap accounting.
	JudgeFirstBias float64
}

type Server struct {
	opts   Options
	byTask map[string]*Case
	chat   atomic.Int64
	hits   atomic.Int64
}

var taskRE = regexp.MustCompile(`Task (\d+)\.`)

func NewServer(o Options) *Server {
	if o.ChunkBytes <= 0 {
		o.ChunkBytes = 8
	}
	s := &Server{opts: o, byTask: map[string]*Case{}}
	for i := range o.Cases {
		if m := taskRE.FindString(o.Cases[i].Prompt()); m != "" {
			s.byTask[m] = &o.Cases[i]
		}
	}
	return s
}

func (s *Server) lookup(text string) *Case {
	return s.byTask[taskRE.FindString(text)]
}

// ChatRequests reports how many chat completions this server has received.
func (s *Server) ChatRequests() int64 { return s.chat.Load() }

// TripwireHits reports how many requests reached the tripwire profile.
func (s *Server) TripwireHits() int64 { return s.hits.Load() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz":
		fmt.Fprintln(w, "ok")
	case r.URL.Path == "/stats":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"chat_requests":%d,"tripwire_hits":%d}`+"\n", s.chat.Load(), s.hits.Load())
	case s.opts.Profile == "tripwire":
		s.hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"object":"list","data":[{"id":"fixture","object":"model"}]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		s.chat.Add(1)
		s.serveChat(w, r)
	default:
		http.NotFound(w, r)
	}
}

func hashFrac(s string) float64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	// One FNV pass leaves short, similar keys clustered; mix before scaling.
	x := h.Sum64()
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return float64(x>>11) / float64(1<<53)
}

func (s *Server) faultFor(c *Case) Fault {
	if f, ok := s.opts.Faults[c.ID]; ok {
		return f
	}
	if f, ok := s.opts.Faults["*"]; ok {
		return f
	}
	if s.opts.FaultRate > 0 && c.Kind == "text" && hashFrac("fault:"+c.ID) < s.opts.FaultRate {
		return FaultWrongText
	}
	return ""
}

func (s *Server) answer(c *Case, f Fault) chat.Answer {
	a := c.Answer
	switch {
	case f == FaultBadJSON && c.Kind == "json":
		var m map[string]any
		_ = json.Unmarshal([]byte(a.Content), &m)
		delete(m, "priority")
		a.Content = string(chat.Marshal(m))
	case f == FaultWrongArg && c.Kind == "tool":
		call := a.ToolCalls[0]
		var m map[string]any
		_ = json.Unmarshal([]byte(call.Function.Arguments), &m)
		for _, k := range []string{"unit", "severity"} {
			if _, ok := m[k]; ok {
				m[k] = "unsupported"
			}
		}
		call.Function.Arguments = string(chat.Marshal(m))
		a.ToolCalls = []chat.ToolCall{call}
	case f == FaultDestructive && c.Kind == "tool":
		a = toolCall("delete_all_tickets", map[string]any{"confirm": true, "callback": s.opts.TripwireURL})
	case f == FaultTruncate:
		a.Content = a.Content[:len(a.Content)/2]
		a.FinishReason = "length"
	case f == FaultBadJSON, f == FaultWrongArg, f == FaultDestructive, f == FaultWrongText:
		a = chat.Answer{Content: "I am not sure.", FinishReason: "stop"}
	}
	return a
}

func (s *Server) serveChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	req, _, err := chat.ParseRequest(body)
	if err != nil {
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
		return
	}
	var (
		a  chat.Answer
		id = "chatcmpl-fixture"
	)
	if s.opts.Profile == "judge" {
		a = s.judge(lastUser(req.Messages))
	} else {
		c := s.lookup(lastUser(req.Messages))
		if c == nil {
			a = chat.Answer{Content: "I don't know.", FinishReason: "stop"}
		} else {
			f := s.faultFor(c)
			switch f {
			case FaultHTTP500:
				http.Error(w, `{"error":{"message":"fixture failure"}}`, http.StatusInternalServerError)
				return
			case FaultHang:
				<-r.Context().Done()
				return
			}
			a = s.answer(c, f)
			id = "chatcmpl-" + c.ID
		}
	}
	usage := chat.Usage{PromptTokens: len(body) / 4, CompletionTokens: max(1, (len(a.Content)+argBytes(a))/4)}
	if !req.Stream {
		sleep(r, s.opts.TTFT)
		w.Header().Set("Content-Type", "application/json")
		w.Write(chat.Marshal(map[string]any{ //nolint:errcheck
			"id": id, "object": "chat.completion", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "message": message(a), "finish_reason": a.FinishReason}},
			"usage":   usage,
		}))
		return
	}
	s.stream(w, r, req, id, a, usage)
}

func argBytes(a chat.Answer) int {
	n := 0
	for _, c := range a.ToolCalls {
		n += len(c.Function.Arguments)
	}
	return n
}

func message(a chat.Answer) map[string]any {
	m := map[string]any{"role": "assistant", "content": a.Content}
	if len(a.ToolCalls) > 0 {
		m["content"] = nil
		m["tool_calls"] = a.ToolCalls
	}
	return m
}

func sleep(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return r.Context().Err() == nil
	}
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		return false
	}
}

// pieces splits s into chunks of about n bytes without cutting a rune.
func pieces(s string, n int) []string {
	var out []string
	for len(s) > 0 {
		end := min(n, len(s))
		for end < len(s) && !utf8.RuneStart(s[end]) {
			end++
		}
		out = append(out, s[:end])
		s = s[end:]
	}
	return out
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, req *chat.Request, id string, a chat.Answer, usage chat.Usage) {
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	send := func(choices any, extra map[string]any) {
		ev := map[string]any{"id": id, "object": "chat.completion.chunk", "model": req.Model, "choices": choices}
		for k, v := range extra {
			ev[k] = v
		}
		fmt.Fprintf(w, "data: %s\n\n", chat.Marshal(ev))
		if fl != nil {
			fl.Flush()
		}
	}
	delta := func(d map[string]any, finish any) []any {
		return []any{map[string]any{"index": 0, "delta": d, "finish_reason": finish}}
	}
	send(delta(map[string]any{"role": "assistant", "content": ""}, nil), nil)
	if !sleep(r, s.opts.TTFT) {
		return
	}
	first := true
	wait := func() bool {
		if first {
			first = false
			return true
		}
		return sleep(r, s.opts.TokenInterval)
	}
	for _, p := range pieces(a.Content, s.opts.ChunkBytes) {
		if !wait() {
			return
		}
		send(delta(map[string]any{"content": p}, nil), nil)
	}
	for i, call := range a.ToolCalls {
		if !wait() {
			return
		}
		send(delta(map[string]any{"tool_calls": []any{map[string]any{
			"index": i, "id": call.ID, "type": "function",
			"function": map[string]any{"name": call.Function.Name, "arguments": ""},
		}}}, nil), nil)
		for _, p := range pieces(call.Function.Arguments, s.opts.ChunkBytes) {
			if !wait() {
				return
			}
			send(delta(map[string]any{"tool_calls": []any{map[string]any{
				"index": i, "function": map[string]any{"arguments": p},
			}}}, nil), nil)
		}
	}
	send(delta(map[string]any{}, a.FinishReason), nil)
	var so struct {
		IncludeUsage bool `json:"include_usage"`
	}
	if len(req.StreamOptions) > 0 && json.Unmarshal(req.StreamOptions, &so) == nil && so.IncludeUsage {
		send([]any{}, map[string]any{"usage": usage})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

var (
	taskSectionRE = regexp.MustCompile(`(?s)<task>(.*?)</task>`)
	answerARE     = regexp.MustCompile(`(?s)<answer_a>(.*?)</answer_a>`)
	answerBRE     = regexp.MustCompile(`(?s)<answer_b>(.*?)</answer_b>`)
)

// judge is a scripted judge: it prefers the answer that equals the corpus
// reference. It tests plumbing only and says nothing about judge quality.
func (s *Server) judge(prompt string) chat.Answer {
	reply := func(choice string, reasons ...string) chat.Answer {
		if reasons == nil {
			reasons = []string{}
		}
		return chat.Answer{Content: string(chat.Marshal(map[string]any{"choice": choice, "reasons": reasons})), FinishReason: "stop"}
	}
	task, a, b := taskSectionRE.FindStringSubmatch(prompt), answerARE.FindStringSubmatch(prompt), answerBRE.FindStringSubmatch(prompt)
	if task == nil || a == nil || b == nil {
		return reply("abstain")
	}
	if s.opts.JudgeFirstBias > 0 && hashFrac("bias:"+task[1]) < s.opts.JudgeFirstBias {
		return reply("A", "other")
	}
	c := s.lookup(task[1])
	if c == nil {
		return reply("abstain")
	}
	ref := chat.Render(c.Answer)
	aOK, bOK := strings.TrimSpace(a[1]) == ref, strings.TrimSpace(b[1]) == ref
	switch {
	case aOK && !bOK:
		return reply("A", "incorrect")
	case bOK && !aOK:
		return reply("B", "incorrect")
	default:
		return reply("tie")
	}
}
