// Package runner makes the worker's outbound inference calls: one to the
// candidate, and the judge comparisons. It never retries and never follows a
// redirect, and it holds no tool executor: an answer that proposes a tool
// call is data.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/telemetry"
)

// maxResponseBytes bounds what the worker reads from a model server.
const maxResponseBytes = 4 << 20

type endpoint struct {
	url     string
	token   string
	timeout time.Duration
}

type Client struct {
	http      *http.Client
	endpoints map[string]endpoint
}

// NewClient resolves every endpoint alias and reads its credential once.
func NewClient(eps map[string]config.Endpoint) (*Client, error) {
	c := &Client{
		endpoints: map[string]endpoint{},
		http: &http.Client{
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
				DisableCompression:  true,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     90 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	for name, e := range eps {
		tok, err := e.Credential()
		if err != nil {
			return nil, fmt.Errorf("endpoint %s: %w", name, err)
		}
		c.endpoints[name] = endpoint{url: strings.TrimRight(e.BaseURL, "/") + "/v1/chat/completions", token: tok, timeout: e.Timeout.D()}
	}
	return c, nil
}

func (c *Client) Has(alias string) bool { _, ok := c.endpoints[alias]; return ok }

// Result is the outcome of one inference call.
type Result struct {
	// ErrClass is empty on success. Otherwise: unknown_endpoint, connect,
	// timeout, transport, http_status, too_large, malformed, unsupported or
	// incomplete.
	ErrClass   string
	HTTPStatus int
	Answer     chat.Answer
	Usage      *chat.Usage
	FirstByte  time.Duration
	Total      time.Duration
	TTFT       *time.Duration
	// Sent is false only when it is certain no request reached the server,
	// which is the one failure whose cost is known to be zero.
	Sent bool
}

func (r Result) OK() bool { return r.ErrClass == "" }

// Chat sends one request and reads the whole answer. Timing starts when the
// request is handed to the transport, the same reference the proxy uses for
// the stable arm.
func (c *Client) Chat(ctx context.Context, alias string, req *chat.Request) Result {
	ep, ok := c.endpoints[alias]
	if !ok {
		return Result{ErrClass: "unknown_endpoint"}
	}
	ctx, cancel := context.WithTimeout(ctx, ep.timeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url, bytes.NewReader(chat.Marshal(req)))
	if err != nil {
		return Result{ErrClass: "transport"}
	}
	hreq.Header.Set("Content-Type", "application/json")
	telemetry.Inject(ctx, hreq.Header.Set)
	if ep.token != "" {
		hreq.Header.Set("Authorization", "Bearer "+ep.token)
	}
	start := time.Now()
	resp, err := c.http.Do(hreq)
	if err != nil {
		var op *net.OpError
		switch {
		case errors.As(err, &op) && op.Op == "dial":
			return Result{ErrClass: "connect"}
		case errors.Is(err, context.DeadlineExceeded):
			return Result{ErrClass: "timeout", Sent: true}
		default:
			return Result{ErrClass: "transport", Sent: true}
		}
	}
	defer resp.Body.Close()
	res := Result{Sent: true, HTTPStatus: resp.StatusCode, FirstByte: time.Since(start)}

	var (
		data  = make([]byte, 0, 4096)
		marks []chat.Mark
		buf   = make([]byte, 16<<10)
	)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if len(data)+n > maxResponseBytes {
				res.ErrClass = "too_large"
				return res
			}
			data = append(data, buf[:n]...)
			marks = append(marks, chat.Mark{End: len(data), At: time.Since(start)})
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			res.ErrClass = "transport"
			if errors.Is(rerr, context.DeadlineExceeded) {
				res.ErrClass = "timeout"
			}
			return res
		}
	}
	res.Total = time.Since(start)
	if resp.StatusCode != http.StatusOK {
		res.ErrClass = "http_status"
		return res
	}
	classify := func(err error) string {
		if errors.Is(err, chat.ErrUnsupported) {
			return "unsupported"
		}
		return "malformed"
	}
	if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		s, err := chat.ParseStream(data, marks)
		switch {
		case err != nil:
			res.ErrClass = classify(err)
		case !s.Complete():
			res.ErrClass = "incomplete"
		default:
			res.Answer, res.Usage, res.TTFT = s.Answer, s.Usage, s.TTFT
		}
		return res
	}
	a, u, err := chat.ParseResponse(data)
	if err != nil {
		res.ErrClass = classify(err)
		return res
	}
	res.Answer, res.Usage = a, u
	return res
}

// CandidateRequest builds the request for the candidate from a stored trace
// request. It changes only what the run declared: the model, the first system
// message, the decoding settings, and an output ceiling that enforces the
// budget. The original request is not modified.
func CandidateRequest(trace *chat.Request, cand config.Candidate, maxOutputTokens int) *chat.Request {
	req := *trace
	req.Messages = append([]chat.Message(nil), trace.Messages...)
	req.Model = cand.Model
	if sp := cand.Treatment.SystemPrompt; sp != nil {
		replaced := false
		for i, m := range req.Messages {
			if m.Role == "system" || m.Role == "developer" {
				req.Messages[i].Content = chat.Content{Text: *sp}
				replaced = true
				break
			}
		}
		if !replaced {
			req.Messages = append([]chat.Message{{Role: "system", Content: chat.Content{Text: *sp}}}, req.Messages...)
		}
	}
	if d := cand.Treatment.Decoding; d != nil {
		if d.Temperature != nil {
			req.Temperature = d.Temperature
		}
		if d.TopP != nil {
			req.TopP = d.TopP
		}
		if d.Seed != nil {
			req.Seed = d.Seed
		}
	}
	limit := maxOutputTokens
	if req.MaxCompletionTokens != nil {
		v := min(*req.MaxCompletionTokens, limit)
		req.MaxCompletionTokens = &v
	} else {
		if req.MaxTokens != nil {
			limit = min(*req.MaxTokens, limit)
		}
		req.MaxTokens = &limit
	}
	req.StreamOptions = nil
	if req.Stream {
		req.StreamOptions = json.RawMessage(`{"include_usage":true}`)
	}
	return &req
}
