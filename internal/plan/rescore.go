package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

// Rescored is what a rescore found in its source run.
type Rescored struct {
	// Members is the source's member count. Every member is copied, so
	// coverage keeps the source's denominator.
	Members int
	// Scorable members still have a readable request and both answers.
	Scorable          int
	WorstCaseMicroUSD int64
	// EarliestExpiry is when the first scorable payload expires.
	EarliestExpiry *time.Time
}

// Rescore creates a run that scores the stored answers of a sealed run
// again, with the judge, rubric and seed r names. Neither model is called.
// Creating it again under the same spec returns the existing run and a nil
// Rescored.
func Rescore(ctx context.Context, st *store.Store, cfg *config.Config, r *config.Run) (*store.Run, *Rescored, error) {
	if r.Spec.Mode != "rescore" {
		return nil, nil, errors.New("only a rescore run scores the answers of another run")
	}
	name := r.Spec.Rescored.Run
	src, err := st.Run(ctx, name)
	if err != nil {
		return nil, nil, fmt.Errorf("run %q, named in spec.rescored.run: %w", name, err)
	}
	if src.Status != "sealed" {
		return nil, nil, fmt.Errorf("%w: run %q is %s, and only a sealed run can be scored again", store.ErrState, name, src.Status)
	}
	from := &config.Run{}
	if err := json.Unmarshal(src.Spec, from); err != nil {
		return nil, nil, fmt.Errorf("run %s: frozen spec: %w", name, err)
	}
	// What was scored is copied from the source, so the frozen spec still
	// says it after retention deletes the source run.
	s, fs := &r.Spec, from.Spec
	s.Candidate, s.Traffic, s.Source, s.Imported = fs.Candidate, fs.Traffic, fs.Source, fs.Imported
	s.Prices.Stable, s.Prices.Candidate = fs.Prices.Stable, fs.Prices.Candidate
	s.Rescored.RunID, s.Rescored.Mode, s.Rescored.SpecDigest = src.ID, src.Mode, src.SpecDigest
	run, err := Freeze(cfg, r)
	if err != nil {
		return nil, nil, err
	}
	run.Route, run.StableRevision, run.PolicyRevision = src.Route, src.StableRevision, src.PolicyRevision
	if existing, err := st.Run(ctx, run.Name); err == nil {
		if existing.SpecDigest == run.SpecDigest {
			return existing, nil, nil
		}
		return nil, nil, fmt.Errorf("%w: a different run named %q already exists", store.ErrState, run.Name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	pairs, err := st.PairSizes(ctx, src.ID)
	if err != nil {
		return nil, nil, err
	}
	res := &Rescored{Members: src.Admitted, Scorable: len(pairs)}
	for _, p := range pairs {
		if res.EarliestExpiry == nil || p.ExpiresAt.Before(*res.EarliestExpiry) {
			e := p.ExpiresAt
			res.EarliestExpiry = &e
		}
		if j := s.Judge; j != nil {
			in := len(j.RubricText) + 2*(p.RequestBytes+p.StableBytes+p.CandidateBytes) + 2048
			res.WorstCaseMicroUSD += 2 * s.Prices.Judge.MicroUSD(in, j.MaxOutputTokens)
		}
	}
	lim := s.Limits
	switch {
	case res.Scorable == 0:
		return nil, res, fmt.Errorf("no member of run %q still has a readable request and both answers", name)
	case res.Members > lim.MaxMembers:
		return nil, res, fmt.Errorf("run %q has %d members and spec.limits.maxMembers is %d", name, res.Members, lim.MaxMembers)
	case res.WorstCaseMicroUSD > lim.MaxSpendMicroUSD:
		return nil, res, fmt.Errorf("%w: worst case %d, limit %d", ErrBudget, res.WorstCaseMicroUSD, lim.MaxSpendMicroUSD)
	}
	created, err := st.RescoreRun(ctx, run, src.ID)
	return created, res, err
}
