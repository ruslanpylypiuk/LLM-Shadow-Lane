package runner

import (
	"context"
	"sync"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
)

// Calibrate runs the judge over golden sets in both orders and scores it
// against the labels. In the results, "stable" stands for a pair's answer a.
func Calibrate(ctx context.Context, c *Client, j *config.Judge, sets []eval.GoldenSet, parallel int) []eval.SetResult {
	ask := func(p eval.GoldenPair, aFirst bool) eval.JudgeResult {
		a, b := eval.GoldenAnswer(p.A), eval.GoldenAnswer(p.B)
		if !aFirst {
			a, b = b, a
		}
		res := c.Chat(ctx, j.Endpoint, JudgeRequestFor(j, eval.GoldenTask(p), a, b))
		if !res.OK() {
			return eval.JudgeResult{Winner: "unavailable"}
		}
		return eval.ParseJudge(res.Answer.Content, aFirst)
	}
	out := make([]eval.SetResult, len(sets))
	sem := make(chan struct{}, max(1, parallel))
	for si, set := range sets {
		first, second := make([]eval.JudgeResult, len(set.Pairs)), make([]eval.JudgeResult, len(set.Pairs))
		var wg sync.WaitGroup
		for i, p := range set.Pairs {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				first[i], second[i] = ask(p, true), ask(p, false)
			})
		}
		wg.Wait()
		out[si] = eval.Score(set, first, second)
	}
	return out
}
