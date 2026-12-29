package proxy

import (
	"testing"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/config"
	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/fixture"
)

// A stock httputil.ReverseProxy cuts some streamed responses: the server
// closes the request body on the first write to the client while the upstream
// transport is still probing that body, and the transport then closes the
// upstream connection. See reqBody. Under the race detector a stock proxy
// fails a few of these in every hundred.
func TestStreamsAreNotCutByRequestBodyClose(t *testing.T) {
	cases := fixture.Corpus(1, 20)
	for name, capture := range map[string]bool{"capture off": false, "capture on": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, fixture.Options{Cases: cases}, func(c *config.Config) { c.Capture.Enabled = capture })
			for i := range 300 {
				c := cases[i%len(cases)]
				resp, got := e.post(e.proxy.URL, chat.Marshal(c.Request), nil)
				if resp.StatusCode != 200 || len(got) == 0 {
					t.Fatalf("request %d (%s) failed with %d", i, c.ID, resp.StatusCode)
				}
			}
		})
	}
}
