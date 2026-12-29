// Package funnel counts what happened to every chat request on its way from
// the proxy to the store. Every lost or excluded capture has a named reason,
// because a candidate can look better because of what is missing.
package funnel

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

type Event int

const (
	Incoming Event = iota
	CaptureDisabled
	OptedOut
	NotSampled
	Sampled
	SlotUnavailable
	RequestTooLarge
	ResponseTooLarge
	ChunkIndexFull
	Partial // client disconnect, upstream error or cut stream
	HandedOff
	StableStatus
	Encoded
	MalformedRequest
	Ineligible
	MalformedResponse
	IncompleteStream
	Secret
	StoreError
	CircuitOpen
	Stored
	Transformed
	Admitted
	numEvents
)

var eventNames = [numEvents]string{
	"incoming", "capture_disabled", "opted_out", "not_sampled", "sampled",
	"slot_unavailable", "request_too_large", "response_too_large",
	"chunk_index_full", "partial", "handed_off", "stable_status", "encoded",
	"malformed_request", "ineligible", "malformed_response",
	"incomplete_stream", "secret", "store_error", "circuit_open", "stored",
	"transformed", "admitted",
}

func (e Event) String() string { return eventNames[e] }

// EventNames lists events in funnel order.
func EventNames() []string { return eventNames[:] }

// Bucket classifies a request by body size. Long requests are the ones most
// likely to be shed, so the funnel is kept per bucket.
type Bucket int

const (
	Lt4K Bucket = iota
	Lt16K
	Lt64K
	Ge64K
	numBuckets
)

var bucketNames = [numBuckets]string{"lt4k", "lt16k", "lt64k", "ge64k"}

func (b Bucket) String() string { return bucketNames[b] }

func BucketNames() []string { return bucketNames[:] }

func BucketOf(bytes int64) Bucket {
	switch {
	case bytes >= 0 && bytes < 4<<10:
		return Lt4K
	case bytes >= 0 && bytes < 16<<10:
		return Lt16K
	case bytes >= 0 && bytes < 64<<10:
		return Lt64K
	default: // also unknown length (chunked upload)
		return Ge64K
	}
}

type Counters struct {
	v [numEvents][numBuckets]atomic.Int64
}

func (c *Counters) Inc(e Event, b Bucket) { c.v[e][b].Add(1) }

func (c *Counters) Get(e Event) int64 {
	var n int64
	for b := range c.v[e] {
		n += c.v[e][b].Load()
	}
	return n
}

// Snapshot returns event -> bucket -> count.
func (c *Counters) Snapshot() map[string]map[string]int64 {
	out := make(map[string]map[string]int64, numEvents)
	for e := range c.v {
		m := make(map[string]int64, numBuckets)
		for b := range c.v[e] {
			m[bucketNames[b]] = c.v[e][b].Load()
		}
		out[eventNames[e]] = m
	}
	return out
}

var desc = prometheus.NewDesc("shadowlane_capture_events_total",
	"Chat requests by capture funnel event and request size bucket.", []string{"event", "size_bucket"}, nil)

func (c *Counters) Describe(ch chan<- *prometheus.Desc) { ch <- desc }

func (c *Counters) Collect(ch chan<- prometheus.Metric) {
	for e := range c.v {
		for b := range c.v[e] {
			ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue,
				float64(c.v[e][b].Load()), eventNames[e], bucketNames[b])
		}
	}
}
