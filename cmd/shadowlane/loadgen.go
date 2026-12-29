package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
)

// callResult is what one client saw.
type callResult struct {
	TTFT  *time.Duration
	Total time.Duration
	// Altered means the client received a complete answer that is not the
	// stable answer. It must never happen.
	Altered bool
	Err     error
}

// call sends one corpus case and compares the answer with the corpus
// reference, timing the stream as a client would.
func call(ctx context.Context, hc *http.Client, base string, c *fixture.Case) callResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/chat/completions",
		bytes.NewReader(chat.Marshal(c.Request)))
	if err != nil {
		return callResult{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := hc.Do(req)
	if err != nil {
		return callResult{Err: err}
	}
	defer resp.Body.Close()
	var (
		data  []byte
		marks []chat.Mark
		buf   = make([]byte, 8<<10)
	)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
			marks = append(marks, chat.Mark{End: len(data), At: time.Since(start)})
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return callResult{Err: rerr}
		}
	}
	res := callResult{Total: time.Since(start)}
	if resp.StatusCode != http.StatusOK {
		res.Err = fmt.Errorf("status %d", resp.StatusCode)
		return res
	}
	var got chat.Answer
	if c.Request.Stream {
		s, err := chat.ParseStream(data, marks)
		if err != nil || !s.Complete() {
			res.Err = errors.New("incomplete or malformed stream")
			return res
		}
		got, res.TTFT = s.Answer, s.TTFT
	} else if got, _, err = chat.ParseResponse(data); err != nil {
		res.Err = err
		return res
	}
	res.Altered = chat.Render(got) != chat.Render(c.Answer)
	return res
}

func runLoadgen(ctx context.Context, args []string) error {
	c := newFlags("loadgen")
	var (
		target   = c.fs.String("target", "", "base URL of the proxy")
		seed     = c.fs.Uint64("seed", defaultSeed, "corpus seed; must match the fixture servers")
		n        = c.fs.Int("cases", 100, "number of corpus cases")
		workers  = c.fs.Int("concurrency", 4, "parallel clients")
		duration = c.fs.Duration("duration", 0, "keep cycling through the corpus this long instead of one pass")
		jsonOut  = c.fs.Bool("json", false, "print the summary as JSON")
	)
	if err := c.fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("usage: shadowlane loadgen --target <proxy URL>")
	}
	cases := fixture.Corpus(*seed, *n)
	hc := &http.Client{Timeout: 2 * time.Minute}
	var (
		mu                              sync.Mutex
		sent, ok, altered, failed, strm int
		firstErr                        error
		wg                              sync.WaitGroup
	)
	jobs := make(chan *fixture.Case)
	for range *workers {
		wg.Go(func() {
			for cs := range jobs {
				r := call(ctx, hc, *target, cs)
				mu.Lock()
				sent++
				switch {
				case r.Err != nil:
					failed++
					if firstErr == nil {
						firstErr = fmt.Errorf("case %s: %w", cs.ID, r.Err)
					}
				case r.Altered:
					altered++
				default:
					ok++
					if cs.Request.Stream {
						strm++
					}
				}
				mu.Unlock()
			}
		})
	}
	stopAt := time.Now().Add(*duration)
feed:
	for {
		for i := range cases {
			select {
			case jobs <- &cases[i]:
			case <-ctx.Done():
				break feed
			}
			if *duration > 0 && time.Now().After(stopAt) {
				break feed
			}
		}
		if *duration == 0 {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if *jsonOut {
		json.NewEncoder(c.fs.Output()).Encode(map[string]int{"sent": sent, "ok": ok, "altered": altered, "errors": failed, "streamed": strm}) //nolint:errcheck
	}
	fmt.Printf("sent %d · identical to the stable answer %d (%d streamed) · altered %d · client errors %d\n", sent, ok, strm, altered, failed)
	if firstErr != nil {
		fmt.Println("first error:", firstErr)
	}
	if altered > 0 || failed > 0 {
		return exitCode(1)
	}
	return nil
}
