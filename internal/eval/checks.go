package eval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
)

// Reason codes are a fixed list. The judge may use only these, and reports
// aggregate by them. Free-text reasoning is never stored.
var ReasonCodes = []string{"incorrect", "incomplete", "off_topic", "format", "refusal", "language", "tool_arguments", "other"}

const maxSchemaBytes = 64 << 10

// noLoader refuses every reference outside the schema itself. A schema in a
// captured request must not make the worker fetch a URL.
type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("remote schema references are disabled: %s", url)
}

func compile(schema []byte) (*jsonschema.Schema, error) {
	if len(schema) > maxSchemaBytes {
		return nil, errors.New("schema too large")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	if err := c.AddResource("mem:///schema.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("mem:///schema.json")
}

// conforms reports whether text is JSON that satisfies schema. A schema that
// cannot be compiled is not the answer's fault: usable is false and the check
// is skipped.
func conforms(schema []byte, text string) (valid, usable bool) {
	sch, err := compile(schema)
	if err != nil {
		return false, false
	}
	inst, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return false, true
	}
	return sch.Validate(inst) == nil, true
}

// violations lists the ways an answer breaks the contract its request
// declared. It judges structure only, never whether the content is right.
func violations(req *chat.Request, a chat.Answer) []string {
	var out []string
	add := func(code string) {
		for _, c := range out {
			if c == code {
				return
			}
		}
		out = append(out, code)
	}
	if strings.TrimSpace(a.Content) == "" && len(a.ToolCalls) == 0 && a.Refusal == "" {
		add("incomplete")
	}
	if len(req.ResponseFormat) > 0 && len(a.ToolCalls) == 0 && a.Refusal == "" {
		var rf struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		}
		if json.Unmarshal(req.ResponseFormat, &rf) == nil {
			switch rf.Type {
			case "json_object":
				var obj map[string]any
				if json.Unmarshal([]byte(a.Content), &obj) != nil {
					add("format")
				}
			case "json_schema":
				if len(rf.JSONSchema.Schema) > 0 {
					if valid, usable := conforms(rf.JSONSchema.Schema, a.Content); usable && !valid {
						add("format")
					}
				}
			}
		}
	}
	declared := map[string]json.RawMessage{}
	for _, t := range req.Tools {
		if t.Function != nil {
			declared[t.Function.Name] = t.Function.Parameters
		}
	}
	for _, call := range a.ToolCalls {
		params, ok := declared[call.Function.Name]
		if !ok {
			add("tool_arguments") // a call to a function that was never offered
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(call.Function.Arguments), &obj) != nil {
			add("tool_arguments")
			continue
		}
		if len(params) > 0 {
			if valid, usable := conforms(params, call.Function.Arguments); usable && !valid {
				add("tool_arguments")
			}
		}
	}
	return out
}

func canonicalJSON(s string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return "", false
	}
	return string(chat.Marshal(v)), true // maps marshal with sorted keys
}

// equivalent reports whether two answers are the same after removing
// differences that cannot matter: surrounding whitespace, JSON key order and
// spacing, and tool-call IDs. Call order is kept.
func equivalent(req *chat.Request, a, b chat.Answer) bool {
	if len(a.ToolCalls) != len(b.ToolCalls) || strings.TrimSpace(a.Refusal) != strings.TrimSpace(b.Refusal) {
		return false
	}
	for i := range a.ToolCalls {
		ca, cb := a.ToolCalls[i].Function, b.ToolCalls[i].Function
		if ca.Name != cb.Name {
			return false
		}
		ja, okA := canonicalJSON(ca.Arguments)
		jb, okB := canonicalJSON(cb.Arguments)
		if !okA || !okB || ja != jb {
			return false
		}
	}
	ta, tb := strings.TrimSpace(a.Content), strings.TrimSpace(b.Content)
	if ta == tb {
		return true
	}
	if len(req.ResponseFormat) > 0 {
		ja, okA := canonicalJSON(ta)
		jb, okB := canonicalJSON(tb)
		return okA && okB && ja == jb
	}
	return false
}

// Check is the result of the deterministic stage.
type Check struct {
	// Outcome is regression, improvement, tie or unresolved. It is empty when
	// both answers honour their contract and differ: the pair needs a judge.
	Outcome string   `json:"outcome,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Codes   []string `json:"codes,omitempty"`
	// StableViolations and CandidateViolations are kept for the drill-down.
	StableViolations    []string `json:"stableViolations,omitempty"`
	CandidateViolations []string `json:"candidateViolations,omitempty"`
	// Flags note things that are tracked without assuming either is wrong.
	Flags []string `json:"flags,omitempty"`
}

// Deterministic applies the same checks to both answers.
//
//   - stable honours its contract and the candidate does not: regression
//   - the reverse: improvement
//   - neither does: unresolved
//   - both do and the answers are equivalent: tie
//   - both do and the answers differ: no outcome; a judge must compare them
func Deterministic(req *chat.Request, stable, candidate chat.Answer) Check {
	c := Check{StableViolations: violations(req, stable), CandidateViolations: violations(req, candidate)}
	if candidate.FinishReason == "length" && stable.FinishReason != "length" {
		c.Flags = append(c.Flags, "candidate_truncated")
	}
	if candidate.Refusal != "" && stable.Refusal == "" {
		c.Flags = append(c.Flags, "candidate_refused")
	}
	sBad, cBad := len(c.StableViolations) > 0, len(c.CandidateViolations) > 0
	switch {
	case !sBad && cBad:
		c.Outcome, c.Codes = "regression", c.CandidateViolations
	case sBad && !cBad:
		c.Outcome, c.Codes = "improvement", c.StableViolations
	case sBad && cBad:
		c.Outcome, c.Reason = "unresolved", "both_failed"
	case equivalent(req, stable, candidate):
		c.Outcome = "tie"
	}
	return c
}
