package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/eval"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/store"
)

// Load reads everything a report needs. With payloads, sanitized request and
// answer text is included for a private drill-down.
func Load(ctx context.Context, st *store.Store, name string, payloads bool, build string) (*Input, error) {
	run, err := st.Run(ctx, name)
	if err != nil {
		return nil, err
	}
	in := &Input{Run: run, Build: build, Now: time.Now()}
	if in.Members, err = st.Members(ctx, run.ID, payloads); err != nil {
		return nil, err
	}
	spec := &config.Run{}
	if err := json.Unmarshal(run.Spec, spec); err != nil {
		return nil, err
	}
	from, to := run.CreatedAt, in.Now
	if run.ClosedAt != nil {
		to = *run.ClosedAt
	}
	if s := spec.Spec.Source; s != nil {
		from, to = s.From, s.To
	}
	if in.Snapshots, err = st.Snapshots(ctx, from, to.Add(15*time.Second)); err != nil {
		return nil, err
	}
	if n := spec.Spec.NoiseFloorRun; n != "" {
		noise, err := st.Run(ctx, n)
		switch {
		case err == nil:
			in.Noise = noise
			if in.NoiseMembers, err = st.Members(ctx, noise.ID, false); err != nil {
				return nil, err
			}
		case !errors.Is(err, store.ErrNotFound):
			return nil, err
		}
	}
	if j := spec.Spec.Judge; j != nil {
		c, err := st.LatestCalibration(ctx, j.Endpoint, j.Model, j.RubricDigest, j.GoldenDigest)
		switch {
		case err == nil:
			in.Calibration = c
		case !errors.Is(err, store.ErrNotFound):
			return nil, err
		}
	}
	return in, nil
}

func fillPayload(c *Case, m store.MemberRow) {
	if m.Trace.Request == nil {
		return
	}
	if req, _, err := chat.ParseRequest(m.Trace.Request); err == nil {
		c.Task = eval.RenderTask(req)
	}
	var a chat.Answer
	if json.Unmarshal(m.Trace.Answer, &a) == nil {
		c.Stable = chat.Render(a)
	}
	if m.Answer != nil && m.Answer.Answer != nil {
		var ca chat.Answer
		if json.Unmarshal(m.Answer.Answer, &ca) == nil {
			c.Candidate = chat.Render(ca)
		}
	}
	if m.Detail != nil {
		var buf bytes.Buffer
		if json.Indent(&buf, m.Detail, "", "  ") == nil {
			c.Detail = buf.String()
		}
	}
}
