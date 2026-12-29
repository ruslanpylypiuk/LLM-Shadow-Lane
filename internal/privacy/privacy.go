// Package privacy rebuilds captured payloads with structured identifiers
// masked. It catches patterns (email, phone, card, IBAN, IP, JWT, common
// secret formats). It does not catch names, addresses or free-text personal
// details, and it does not make data anonymous.
package privacy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
)

type detector struct {
	kind  string
	re    *regexp.Regexp
	valid func(string) bool
}

var detectors = []detector{
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`), nil},
	{"email", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`), nil},
	{"iban", regexp.MustCompile(`\b[A-Z]{2}[0-9]{2}(?: ?[A-Z0-9]){11,30}\b`), validIBAN},
	{"card", regexp.MustCompile(`\b[0-9](?:[ -]?[0-9]){12,18}\b`), validLuhn},
	{"ip", regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`), validIPv4},
	{"phone", regexp.MustCompile(`\+[0-9][0-9 ().-]{6,18}[0-9]|\([0-9]{3}\) ?[0-9]{3}-[0-9]{4}|\b[0-9]{3}-[0-9]{3}-[0-9]{4}\b`), validPhone},
}

// secretRE matches credential formats. A capture containing one is dropped
// whole: a masked secret is still a record that a secret was sent.
var secretRE = regexp.MustCompile(strings.Join([]string{
	`\bsk-[A-Za-z0-9_-]{20,}`,
	`\bAKIA[0-9A-Z]{16}\b`,
	`\bgh[pousr]_[A-Za-z0-9]{36,}`,
	`\bgithub_pat_[A-Za-z0-9_]{20,}`,
	`\bglpat-[A-Za-z0-9_-]{20,}`,
	`\bxox[baprs]-[A-Za-z0-9-]{10,}`,
	`\bAIza[0-9A-Za-z_-]{35}`,
	`\bhf_[A-Za-z0-9]{30,}`,
	`-----BEGIN [A-Z ]*PRIVATE KEY-----`,
	`(?i)\b(?:password|passwd|api[_-]?key|secret[_-]?key|access[_-]?token)\b['"]?\s*[:=]\s*['"]?[^\s'"]{8,}`,
}, "|"))

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func validLuhn(s string) bool {
	d := digits(s)
	if len(d) < 13 || len(d) > 19 {
		return false
	}
	sum := 0
	for i := 0; i < len(d); i++ {
		n := int(d[len(d)-1-i] - '0')
		if i%2 == 1 {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0
}

func validIBAN(s string) bool {
	s = strings.ReplaceAll(s, " ", "")
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	var b strings.Builder
	for _, r := range s[4:] + s[:4] {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			fmt.Fprintf(&b, "%d", r-'A'+10)
		default:
			return false
		}
	}
	n, ok := new(big.Int).SetString(b.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

func validIPv4(s string) bool {
	for _, part := range strings.Split(s, ".") {
		n := 0
		for _, r := range part {
			n = n*10 + int(r-'0')
		}
		if n > 255 || (len(part) > 1 && part[0] == '0') {
			return false
		}
	}
	return true
}

func validPhone(s string) bool {
	n := len(digits(s))
	return n >= 8 && n <= 15
}

// Policy selects which identifiers are masked and whether secrets drop a capture.
type Policy struct {
	mask         map[string]bool
	dropOnSecret bool
}

func NewPolicy(mask, dropOn []string) Policy {
	p := Policy{mask: map[string]bool{}}
	for _, m := range mask {
		p.mask[m] = true
	}
	for _, d := range dropOn {
		if d == "secret" {
			p.dropOnSecret = true
		}
	}
	return p
}

// Session masks one trace. The same value gets the same placeholder in the
// request and in both answers, so references stay intact.
type Session struct {
	policy  Policy
	seen    map[string]string
	counts  map[string]int
	changed bool
	secret  bool
}

func (p Policy) NewSession() *Session {
	return &Session{policy: p, seen: map[string]string{}, counts: map[string]int{}}
}

// Changed reports whether any text was altered since the last ResetChanged.
func (s *Session) Changed() bool { return s.changed }

// ResetChanged lets a caller track one payload at a time with a shared mapping.
func (s *Session) ResetChanged() { s.changed = false }

// Secret reports whether a suspected secret was seen. The capture must be dropped.
func (s *Session) Secret() bool { return s.secret }

// Text masks one string.
func (s *Session) Text(in string) string {
	if in == "" {
		return in
	}
	if s.policy.dropOnSecret && secretRE.MatchString(in) {
		s.secret = true
	}
	out := in
	for _, d := range detectors {
		if !s.policy.mask[d.kind] {
			continue
		}
		out = d.re.ReplaceAllStringFunc(out, func(m string) string {
			if d.valid != nil && !d.valid(m) {
				return m
			}
			key := d.kind + "\x00" + m
			ph, ok := s.seen[key]
			if !ok {
				s.counts[d.kind]++
				ph = fmt.Sprintf("<%s_%d>", strings.ToUpper(d.kind), s.counts[d.kind])
				s.seen[key] = ph
			}
			return ph
		})
	}
	if out != in {
		s.changed = true
	}
	return out
}

// jsonText masks the string and number leaves of a JSON document. The
// document is re-encoded only if a leaf changed, so untouched payloads keep
// their exact bytes. Invalid JSON is masked as plain text.
func (s *Session) jsonText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return s.Text(raw)
	}
	before := s.changed
	s.changed = false
	v = s.walk(v)
	leafChanged := s.changed
	s.changed = before || leafChanged
	if !leafChanged {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return s.Text(raw)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func (s *Session) walk(v any) any {
	switch t := v.(type) {
	case string:
		return s.Text(t)
	case json.Number:
		if m := s.Text(t.String()); m != t.String() {
			return m
		}
		return t
	case []any:
		for i := range t {
			t[i] = s.walk(t[i])
		}
	case map[string]any:
		for k, e := range t {
			t[k] = s.walk(e)
		}
	}
	return v
}

func (s *Session) raw(r json.RawMessage) json.RawMessage {
	if len(r) == 0 {
		return r
	}
	return json.RawMessage(s.jsonText(string(r)))
}

func (s *Session) toolCalls(calls []chat.ToolCall) {
	for i := range calls {
		calls[i].Function.Arguments = s.jsonText(calls[i].Function.Arguments)
	}
}

// Request masks every text-bearing field of a request in place: message
// history, tool results, tool-call arguments, tool descriptions and schemas.
func (s *Session) Request(r *chat.Request) {
	for i := range r.Messages {
		m := &r.Messages[i]
		m.Content.Text = s.Text(m.Content.Text)
		for j := range m.Content.Parts {
			m.Content.Parts[j].Text = s.Text(m.Content.Parts[j].Text)
		}
		m.Name = s.Text(m.Name)
		s.toolCalls(m.ToolCalls)
	}
	for i := range r.Tools {
		if f := r.Tools[i].Function; f != nil {
			f.Description = s.Text(f.Description)
			f.Parameters = s.raw(f.Parameters)
		}
	}
	r.ResponseFormat = s.raw(r.ResponseFormat)
	r.Stop = s.raw(r.Stop)
}

// Answer masks an answer in place.
func (s *Session) Answer(a *chat.Answer) {
	a.Content = s.Text(a.Content)
	a.Refusal = s.Text(a.Refusal)
	s.toolCalls(a.ToolCalls)
}
