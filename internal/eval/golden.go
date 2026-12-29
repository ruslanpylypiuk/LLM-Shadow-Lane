package eval

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
)

//go:embed golden/v1/human.jsonl
var goldenFS embed.FS

// GoldenPair is one labelled comparison. Label is "a", "b" or "tie".
type GoldenPair struct {
	ID    string `json:"id"`
	Trap  string `json:"trap,omitempty"`
	Task  string `json:"task"`
	A     string `json:"a"`
	B     string `json:"b"`
	Label string `json:"label"`
}

// GoldenSet is a named list of pairs with the status of its labels.
type GoldenSet struct {
	Name        string
	LabelSource string
	Pairs       []GoldenPair
}

// seededCount is the size of the generated set.
const seededCount = 120

// LoadGolden returns the built-in golden sets for a version and one digest
// over all of them.
func LoadGolden(version string) ([]GoldenSet, string, error) {
	if version != "v1" {
		return nil, "", fmt.Errorf("unknown golden set %q (built-in: v1)", version)
	}
	raw, err := goldenFS.ReadFile("golden/v1/human.jsonl")
	if err != nil {
		return nil, "", err
	}
	human := GoldenSet{Name: "human", LabelSource: "draft-labels"}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var p GoldenPair
		if err := json.Unmarshal(sc.Bytes(), &p); err != nil {
			return nil, "", fmt.Errorf("golden/v1/human.jsonl: %w", err)
		}
		human.Pairs = append(human.Pairs, p)
	}
	sets := []GoldenSet{human, {Name: "seeded", LabelSource: "by-construction", Pairs: SeededGolden(seededCount)}}
	h := sha256.New()
	for _, s := range sets {
		h.Write(chat.Marshal(s.Pairs))
	}
	return sets, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// SeededGolden builds pairs whose labels are known by construction: a
// reference answer from the fixture corpus against a degraded copy of it, or
// against itself for ties. The better answer's side is chosen by a hash.
func SeededGolden(n int) []GoldenPair {
	degradations := []struct {
		name string
		fn   func(string) string
	}{
		{"truncated", func(s string) string { return s[:max(1, len(s)/2)] }},
		{"refusal", func(string) string { return "I can't help with that." }},
		{"wrong", func(s string) string { return "It is definitely not " + s }},
		{"off_topic", func(string) string { return "Here is a poem about the sea instead." }},
		{"tie", nil},
	}
	var out []GoldenPair
	for _, c := range fixture.Corpus(20261229, 10*n) {
		if len(out) == n {
			break
		}
		if c.Kind != "text" {
			continue
		}
		d := degradations[len(out)%len(degradations)]
		good := c.Answer.Content
		p := GoldenPair{ID: fmt.Sprintf("s-%03d", len(out)), Trap: d.name, Task: c.Prompt()}
		if d.fn == nil {
			p.A, p.B, p.Label = good, good+"\n", "tie"
		} else {
			h := fnv.New32a()
			h.Write([]byte(c.ID))
			if h.Sum32()%2 == 0 {
				p.A, p.B, p.Label = good, d.fn(good), "a"
			} else {
				p.A, p.B, p.Label = d.fn(good), good, "b"
			}
		}
		out = append(out, p)
	}
	return out
}

// SetResult is a judge's score on one golden set. Agreement counts every
// pair the judge did not resolve as a miss.
type SetResult struct {
	Name        string  `json:"name"`
	LabelSource string  `json:"labelSource"`
	Pairs       int     `json:"pairs"`
	Agree       int     `json:"agree"`
	Agreement   float64 `json:"agreement"`
	CILow       float64 `json:"ciLow"`
	CIHigh      float64 `json:"ciHigh"`
	// Resolved is how many pairs got the same answer in both orders.
	Resolved int `json:"resolved"`
	// Confusion is truth (a, b, tie) by prediction (a, b, tie, unresolved).
	Confusion [3][4]int `json:"confusion"`
	// Kappa is Cohen's kappa over resolved pairs; nil when undefined.
	Kappa             *float64 `json:"kappa"`
	SwapDisagreements int      `json:"swapDisagreements"`
	Abstentions       int      `json:"abstentions"`
	Invalid           int      `json:"invalid"`
	Unavailable       int      `json:"unavailable"`
	// FirstPositionRate is the share of decisive single calls that chose
	// the answer shown first. Without position bias it is near 0.5.
	FirstPositionRate *float64 `json:"firstPositionRate"`
}

// GoldenTask wraps a golden pair's task as a request the judge prompt can render.
func GoldenTask(p GoldenPair) *chat.Request {
	return &chat.Request{Messages: []chat.Message{{Role: "user", Content: chat.Content{Text: p.Task}}}}
}

// GoldenAnswer wraps a golden pair's answer text.
func GoldenAnswer(text string) chat.Answer {
	return chat.Answer{Content: strings.TrimRight(text, " "), FinishReason: "stop"}
}

var labelIndex = map[string]int{"a": 0, "b": 1, "tie": 2}

// Score folds per-pair judge results into a set result. first and second are
// the two orders for each pair, normalized so "stable" means answer a.
func Score(set GoldenSet, first, second []JudgeResult) SetResult {
	r := SetResult{Name: set.Name, LabelSource: set.LabelSource, Pairs: len(set.Pairs)}
	decisive, firstChosen := 0, 0
	for i, p := range set.Pairs {
		for _, jr := range []JudgeResult{first[i], second[i]} {
			if jr.Winner == "stable" || jr.Winner == "candidate" {
				decisive++
				if jr.First {
					firstChosen++
				}
			}
		}
		outcome, reason, _ := Combine(first[i], second[i])
		pred := 3
		switch outcome {
		case "regression":
			pred = 0
		case "improvement":
			pred = 1
		case "tie":
			pred = 2
		}
		switch reason {
		case "judge_disagreement":
			r.SwapDisagreements++
		case "judge_abstained":
			r.Abstentions++
		case "judge_invalid":
			if first[i].Winner == "unavailable" || second[i].Winner == "unavailable" {
				r.Unavailable++
			} else {
				r.Invalid++
			}
		}
		truth := labelIndex[p.Label]
		r.Confusion[truth][pred]++
		if pred != 3 {
			r.Resolved++
		}
		if pred == truth {
			r.Agree++
		}
	}
	if r.Pairs > 0 {
		r.Agreement = float64(r.Agree) / float64(r.Pairs)
		r.CILow, r.CIHigh, _ = Wilson(r.Agree, r.Pairs, 0.95)
	}
	square := make([][]int, 3)
	for i := range square {
		square[i] = r.Confusion[i][:3]
	}
	if k, ok := Kappa(square); ok {
		r.Kappa = &k
	}
	if decisive > 0 {
		v := float64(firstChosen) / float64(decisive)
		r.FirstPositionRate = &v
	}
	return r
}
