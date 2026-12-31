// Package plan freezes run specs and builds replay manifests. A manifest
// lists exactly which traces a replay will use and what it can cost at
// worst, before any inference call is made.
package plan

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

const ManifestSchema = "shadowlane.plan/v1"

// Freeze resolves everything a run refers to by name into the spec itself,
// so the stored spec is self-contained, and builds the run row.
func Freeze(cfg *config.Config, r *config.Run) (*store.Run, error) {
	if _, ok := cfg.Endpoints[r.Spec.Candidate.Endpoint]; !ok && r.Spec.Mode != "import" {
		return nil, fmt.Errorf("candidate endpoint %q is not defined in the deployment config", r.Spec.Candidate.Endpoint)
	}
	if j := r.Spec.Judge; j != nil {
		if _, ok := cfg.Endpoints[j.Endpoint]; !ok {
			return nil, fmt.Errorf("judge endpoint %q is not defined in the deployment config", j.Endpoint)
		}
		text, digest, err := eval.LoadRubric(j.Rubric)
		if err != nil {
			return nil, err
		}
		_, golden, err := eval.LoadGolden(j.GoldenSet)
		if err != nil {
			return nil, err
		}
		j.RubricText, j.RubricDigest, j.GoldenDigest = text, digest, golden
	}
	spec, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	route, stable := cfg.Serving.Route, cfg.Serving.Stable.Revision
	if s := r.Spec.Source; s != nil && s.Route != "" {
		route = s.Route
	}
	if im := r.Spec.Imported; im != nil {
		route, stable = ImportRoute(r.Metadata.Name), im.StableRevision
	}
	return &store.Run{
		ID:             store.NewID(),
		Name:           r.Metadata.Name,
		Mode:           r.Spec.Mode,
		Spec:           spec,
		SpecDigest:     config.Digest(r),
		StableRevision: stable,
		PolicyRevision: cfg.Capture.PolicyRevision,
		Route:          route,
		Deadline:       time.Now().Add(r.Spec.Limits.Deadline.D()),
		MaxMembers:     r.Spec.Limits.MaxMembers,
		Budget:         r.Spec.Limits.MaxSpendMicroUSD,
	}, nil
}

type Member struct {
	TraceID     string `json:"traceId"`
	InputDigest string `json:"inputDigest"`
	Cohort      string `json:"cohort"`
}

type SampleSize struct {
	ExpectedRate float64 `json:"expectedRate"`
	HalfWidth    float64 `json:"halfWidth"`
	Confidence   float64 `json:"confidence"`
	Needed       int     `json:"needed"`
}

// Manifest is the output of a replay dry run.
type Manifest struct {
	Schema         string      `json:"schema"`
	Run            *config.Run `json:"run"`
	SpecDigest     string      `json:"specDigest"`
	StableRevision string      `json:"stableRevision"`
	PolicyRevision string      `json:"policyRevision"`
	Route          string      `json:"route"`
	// Eligible is how many stored traces matched the source filter.
	Eligible   int `json:"eligible"`
	Selected   int `json:"selected"`
	Primary    int `json:"primary"`
	Diagnostic int `json:"diagnostic"`
	// DuplicateInputs counts selected members whose request equals an earlier
	// member's. Duplicates break the independence the interval assumes.
	DuplicateInputs int `json:"duplicateInputs"`
	// ExpectedCalls is one candidate call and, with a judge, at most two
	// judge calls per member. Replay makes no stable calls.
	ExpectedCalls int `json:"expectedCalls"`
	// WorstCaseMicroUSD assumes every call uses its full input and output
	// ceiling. The planning bound on judge input is an estimate; the exact
	// reservation is made per call at dispatch.
	WorstCaseMicroUSD int64      `json:"worstCaseMicroUSD"`
	BudgetMicroUSD    int64      `json:"budgetMicroUSD"`
	SampleSize        SampleSize `json:"sampleSize"`
	// EarliestExpiry is when the first selected payload expires.
	EarliestExpiry *time.Time `json:"earliestExpiry"`
	Members        []Member   `json:"members"`
	Digest         string     `json:"digest"`
}

func rank(seed int64, traceID string) uint64 {
	h := sha256.New()
	binary.Write(h, binary.BigEndian, seed) //nolint:errcheck
	h.Write([]byte("replay:" + traceID))
	return binary.BigEndian.Uint64(h.Sum(nil))
}

// ErrBudget means the replay cannot fit its worst case in the run's limit.
var ErrBudget = errors.New("worst-case spend exceeds spec.limits.maxSpendMicroUSD")

// Build selects the members of a replay and prices its worst case. It reads
// trace metadata only and sends nothing.
func Build(ctx context.Context, st *store.Store, cfg *config.Config, r *config.Run) (*Manifest, *store.Run, error) {
	if r.Spec.Mode != "replay" {
		return nil, nil, errors.New("only a replay run has a plan")
	}
	run, err := Freeze(cfg, r)
	if err != nil {
		return nil, nil, err
	}
	src, lim := r.Spec.Source, r.Spec.Limits
	metas, err := st.Candidates(ctx, store.TraceQuery{
		From: src.From, To: src.To,
		StableRevision: run.StableRevision, PolicyRevision: run.PolicyRevision,
		Route: src.Route, Stream: src.Stream, IncludeTransformed: src.IncludeTransformed,
		MinRemaining: lim.Deadline.D(),
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(metas, func(i, j int) bool {
		a, b := rank(r.Spec.Seed, metas[i].ID), rank(r.Spec.Seed, metas[j].ID)
		if a != b {
			return a < b
		}
		return metas[i].ID < metas[j].ID
	})
	m := &Manifest{
		Schema: ManifestSchema, Run: r, SpecDigest: run.SpecDigest,
		StableRevision: run.StableRevision, PolicyRevision: run.PolicyRevision, Route: run.Route,
		Eligible: len(metas), BudgetMicroUSD: lim.MaxSpendMicroUSD,
		SampleSize: SampleSize{ExpectedRate: 0.03, HalfWidth: 0.01, Confidence: 0.95, Needed: eval.SampleSize(0.03, 0.01, 0.95)},
	}
	if p := r.Spec.AdvisoryPolicy; p != nil {
		m.SampleSize = SampleSize{ExpectedRate: p.MaxRegressionRate, HalfWidth: p.MaxRegressionRate / 3, Confidence: p.Confidence,
			Needed: eval.SampleSize(p.MaxRegressionRate, p.MaxRegressionRate/3, p.Confidence)}
	}
	metas = metas[:min(len(metas), src.Limit, lim.MaxMembers)]
	treatment := 256
	if sp := r.Spec.Candidate.Treatment.SystemPrompt; sp != nil {
		treatment += 2 * len(*sp)
	}
	seen := map[string]bool{}
	for _, t := range metas {
		cohort := "primary"
		if t.Fidelity != "exact" {
			cohort = "diagnostic"
			m.Diagnostic++
		} else {
			m.Primary++
		}
		if seen[t.InputDigest] {
			m.DuplicateInputs++
		}
		seen[t.InputDigest] = true
		if m.EarliestExpiry == nil || t.ExpiresAt.Before(*m.EarliestExpiry) {
			e := t.ExpiresAt
			m.EarliestExpiry = &e
		}
		m.Members = append(m.Members, Member{TraceID: t.ID, InputDigest: t.InputDigest, Cohort: cohort})
		m.ExpectedCalls++
		m.WorstCaseMicroUSD += r.Spec.Prices.Candidate.MicroUSD(t.RequestBytes+treatment, lim.MaxOutputTokens)
		if j := r.Spec.Judge; j != nil {
			in := len(j.RubricText) + 2*t.RequestBytes + 2*t.AnswerBytes + 16*lim.MaxOutputTokens + 2048
			m.ExpectedCalls += 2
			m.WorstCaseMicroUSD += 2 * r.Spec.Prices.Judge.MicroUSD(in, j.MaxOutputTokens)
		}
	}
	m.Selected = len(m.Members)
	m.Digest = config.Digest(struct {
		Spec    string
		Members []Member
	}{run.SpecDigest, m.Members})
	run.ManifestDigest = &m.Digest
	if m.Selected == 0 {
		return m, run, errors.New("no stored trace matches the source filter and outlives the run deadline")
	}
	if m.WorstCaseMicroUSD > lim.MaxSpendMicroUSD {
		return m, run, fmt.Errorf("%w: worst case %d, limit %d", ErrBudget, m.WorstCaseMicroUSD, lim.MaxSpendMicroUSD)
	}
	return m, run, nil
}

// Apply creates the run a manifest describes. The plan is rebuilt and must
// produce the same digest: if a member expired or the spec or an endpoint
// changed since the dry run, nothing is created.
func Apply(ctx context.Context, st *store.Store, cfg *config.Config, r *config.Run, digest string) (*store.Run, error) {
	if existing, err := st.Run(ctx, r.Metadata.Name); err == nil {
		if existing.ManifestDigest != nil && *existing.ManifestDigest == digest {
			return existing, nil
		}
		return nil, fmt.Errorf("%w: a different run named %q already exists", store.ErrState, r.Metadata.Name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	m, run, err := Build(ctx, st, cfg, r)
	if err != nil {
		return nil, err
	}
	if m.Digest != digest {
		return nil, fmt.Errorf("the plan changed since the dry run (now %s): a trace expired or was purged, or the spec or config changed; run --dry-run again", m.Digest)
	}
	members := make([]store.ReplayMember, len(m.Members))
	for i, mm := range m.Members {
		members[i] = store.ReplayMember{TraceID: mm.TraceID, Cohort: mm.Cohort}
	}
	return st.CreateRun(ctx, run, members)
}
