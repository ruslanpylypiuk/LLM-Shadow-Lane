package plan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/funnel"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/privacy"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

// ImportRoute is the route of an imported run's traces. The prefix keeps
// them out of shadow runs and replay plans.
func ImportRoute(run string) string { return "import/" + run }

// A line of an import file: a chat completion request and the two response
// bodies that answered it.
type importLine struct {
	Request   json.RawMessage `json:"request"`
	Stable    json.RawMessage `json:"stable"`
	Candidate json.RawMessage `json:"candidate"`
}

// Skip is a line that was not imported.
type Skip struct {
	Line   int
	Reason string
}

// Imported is the outcome of an import.
type Imported struct {
	Lines             int
	Primary           int
	Diagnostic        int
	Skipped           []Skip
	WorstCaseMicroUSD int64
}

// traceID derives an imported pair's trace ID from the run name and the line.
// The store hands out work in trace ID order, and the seed and the trace ID
// pick which of a pair's two prompts the judge gets first, so the same file
// under the same run name is judged in the same sequence every time.
func traceID(run string, line int, raw []byte) string {
	h := sha256.New()
	for _, f := range [][]byte{[]byte("shadowlane import trace v1"), []byte(run), []byte(strconv.Itoa(line)), raw} {
		fmt.Fprintf(h, "%d:", len(f))
		h.Write(f)
	}
	b := h.Sum(nil)[:16]
	b[6] = (b[6] & 0x0f) | 0x80
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// readPairs sanitizes every line as a capture would be. One masking session
// covers the request and both answers, so a masked value reads the same in
// all three. A pair that masking changed goes to the diagnostic cohort.
func readPairs(cfg *config.Config, r *config.Run, data []byte) ([]store.ImportedPair, *Imported) {
	policy := privacy.NewPolicy(cfg.Capture.Mask, cfg.Capture.DropOn)
	now := time.Now()
	res := &Imported{}
	var pairs []store.ImportedPair
	for i, raw := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		res.Lines++
		skip := func(reason string) { res.Skipped = append(res.Skipped, Skip{Line: i + 1, Reason: reason}) }
		var line importLine
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&line); err != nil || line.Request == nil || line.Stable == nil || line.Candidate == nil {
			skip("malformed_line")
			continue
		}
		req, reason, err := chat.ParseRequest(line.Request)
		if err != nil {
			skip("malformed_request")
			continue
		}
		if reason != "" {
			skip("ineligible_request")
			continue
		}
		stable, usage, err := chat.ParseResponse(line.Stable)
		if err != nil {
			skip("unreadable_stable")
			continue
		}
		candidate, candUsage, err := chat.ParseResponse(line.Candidate)
		if err != nil {
			skip("unreadable_candidate")
			continue
		}
		sess := policy.NewSession()
		sess.Request(req)
		sess.Answer(&stable)
		sess.Answer(&candidate)
		if sess.Secret() {
			skip("secret")
			continue
		}
		fidelity, cohort := "exact", "primary"
		if sess.Changed() {
			fidelity, cohort = "transformed", "diagnostic"
			res.Diagnostic++
		} else {
			res.Primary++
		}
		req.StreamOptions = nil
		reqJSON := chat.Marshal(req)
		sum := sha256.Sum256(reqJSON)
		t := &store.Trace{
			ID: traceID(r.Metadata.Name, i+1, raw), CapturedAt: now, ExpiresAt: now.Add(cfg.Capture.Retention.Payloads.D()),
			Route: ImportRoute(r.Metadata.Name), StableRevision: r.Spec.Imported.StableRevision, PolicyRevision: cfg.Capture.PolicyRevision,
			Model: req.Model, Stream: req.Stream, Fidelity: fidelity,
			SizeBucket: funnel.BucketOf(int64(len(line.Request))).String(), HasTools: len(req.Tools) > 0,
			RequestBytes: len(line.Request), InputDigest: "sha256:" + hex.EncodeToString(sum[:]),
			Request: reqJSON, Answer: chat.Marshal(stable),
		}
		if usage != nil {
			t.PromptTokens, t.CompletionTokens = &usage.PromptTokens, &usage.CompletionTokens
		}
		a := &store.Answer{Status: "ok", Answer: chat.Marshal(candidate)}
		if candUsage != nil {
			a.PromptTokens, a.CompletionTokens = &candUsage.PromptTokens, &candUsage.CompletionTokens
		}
		// A case's ordinal is its line in the file, so a report row can be
		// found again in the source.
		pairs = append(pairs, store.ImportedPair{Trace: t, Ordinal: i + 1, Cohort: cohort, Answer: a})
		if j := r.Spec.Judge; j != nil {
			in := len(j.RubricText) + 2*(len(reqJSON)+len(t.Answer)+len(a.Answer)) + 2048
			res.WorstCaseMicroUSD += 2 * r.Spec.Prices.Judge.MicroUSD(in, j.MaxOutputTokens)
		}
	}
	return pairs, res
}

// Import creates a run from a file of pairs. shadowlane calls neither model:
// the worker scores the answers the file holds. Importing the same file under
// the same spec again returns the existing run and a nil Imported.
func Import(ctx context.Context, st *store.Store, cfg *config.Config, r *config.Run, data []byte) (*store.Run, *Imported, error) {
	if r.Spec.Mode != "import" {
		return nil, nil, errors.New("only an import run takes a file of pairs")
	}
	// The rubric text is needed to price the judge calls.
	if _, err := Freeze(cfg, r); err != nil {
		return nil, nil, err
	}
	pairs, res := readPairs(cfg, r, data)
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	im := r.Spec.Imported
	im.FileDigest, im.Lines, im.Skipped = digest, res.Lines, nil
	for _, s := range res.Skipped {
		if im.Skipped == nil {
			im.Skipped = map[string]int{}
		}
		im.Skipped[s.Reason]++
	}
	run, err := Freeze(cfg, r)
	if err != nil {
		return nil, nil, err
	}
	run.ManifestDigest = &digest
	if existing, err := st.Run(ctx, run.Name); err == nil {
		if existing.SpecDigest == run.SpecDigest {
			return existing, nil, nil
		}
		return nil, nil, fmt.Errorf("%w: a different run named %q already exists", store.ErrState, run.Name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	lim := r.Spec.Limits
	switch {
	case len(pairs) == 0:
		return nil, res, errors.New("no line of the file could be imported")
	case len(pairs) > lim.MaxMembers:
		return nil, res, fmt.Errorf("the file holds %d usable pairs and spec.limits.maxMembers is %d", len(pairs), lim.MaxMembers)
	case res.WorstCaseMicroUSD > lim.MaxSpendMicroUSD:
		return nil, res, fmt.Errorf("%w: worst case %d, limit %d", ErrBudget, res.WorstCaseMicroUSD, lim.MaxSpendMicroUSD)
	}
	// A purge is recorded by trace ID and outlives the trace. A line that
	// gets the same ID again would be stored and then half deleted by the
	// next cleanup.
	lines := map[string]int{}
	ids := make([]string, len(pairs))
	for i, p := range pairs {
		ids[i], lines[p.Trace.ID] = p.Trace.ID, p.Ordinal
	}
	purged, err := st.PurgedTraces(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	if len(purged) > 0 {
		at := make([]string, len(purged))
		for i, id := range purged {
			at[i] = strconv.Itoa(lines[id])
		}
		return nil, res, fmt.Errorf("%w: these lines were purged from an earlier import under run name %q and stay purged under it: %s",
			store.ErrState, run.Name, strings.Join(at, ", "))
	}
	created, err := st.ImportRun(ctx, run, pairs)
	return created, res, err
}
