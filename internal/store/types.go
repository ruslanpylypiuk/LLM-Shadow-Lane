// Package store is the PostgreSQL system of record: traces, runs, the work
// queue, the budget ledger and results.
package store

import (
	"errors"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	// ErrLeaseLost means another worker took over the member. The caller must
	// stop writing: its results are stale.
	ErrLeaseLost = errors.New("lease lost")
	// ErrBudget means the reservation would exceed the run's spend limit.
	ErrBudget = errors.New("budget exhausted")
	ErrState  = errors.New("invalid state")
)

// Trace is one sanitized capture: a request and the answer that was served.
type Trace struct {
	ID               string
	CapturedAt       time.Time
	ExpiresAt        time.Time
	Route            string
	StableRevision   string
	PolicyRevision   string
	Model            string
	Stream           bool
	Fidelity         string // exact | transformed
	SizeBucket       string
	HasTools         bool
	RequestBytes     int
	InputDigest      string
	FirstByteMs      float64
	TTFTMs           *float64
	TotalMs          float64
	PromptTokens     *int
	CompletionTokens *int
	// Request and Answer are sanitized JSON. They are nil once the payload
	// has expired or been purged.
	Request []byte
	Answer  []byte
}

type Run struct {
	ID             string
	Name           string
	Mode           string // shadow | replay | import | rescore
	Status         string // open | closed | sealed | cancelled
	Spec           []byte // frozen JSON of config.Run
	SpecDigest     string
	ManifestDigest *string
	StableRevision string
	PolicyRevision string
	Route          string
	CreatedAt      time.Time
	Deadline       time.Time
	ClosedAt       *time.Time
	SealedAt       *time.Time
	MaxMembers     int
	Admitted       int
	Budget         int64
	Reserved       int64
	Spent          int64
	// Pending is the number of members that are not terminal yet.
	Pending int
}

// ReplayMember is one planned member of a replay run.
type ReplayMember struct {
	TraceID string
	Cohort  string
}

// ImportedPair is one member of an imported run: a sanitized trace and the
// candidate answer that came with it.
type ImportedPair struct {
	Trace   *Trace
	Ordinal int
	Cohort  string
	Answer  *Answer
}

// PairSize is one member of a sealed run whose request and both answers can
// still be read: their sizes in bytes, and when the payload expires.
type PairSize struct {
	RequestBytes   int
	StableBytes    int
	CandidateBytes int
	ExpiresAt      time.Time
}

// Lease is a worker's claim on one member. Token fences stale writers.
type Lease struct {
	RunID   string
	TraceID string
	Token   int64
}

const (
	KindCandidate = "candidate"
	KindJudgeAB   = "judge_ab"
	KindJudgeBA   = "judge_ba"

	AttemptDispatched = "dispatched"
	AttemptOK         = "ok"
	AttemptFailed     = "failed"
	AttemptUnknown    = "unknown"
)

type Attempt struct {
	Kind       string
	Status     string
	Reserved   int64
	Actual     *int64
	ErrorClass string
	Result     *string
}

// Answer is the candidate's result for one member.
type Answer struct {
	Status           string // ok | failed
	ErrorClass       string
	HTTPStatus       int
	Answer           []byte
	FirstByteMs      *float64
	TTFTMs           *float64
	TotalMs          *float64
	QueueMs          *float64
	PromptTokens     *int
	CompletionTokens *int
}

// Member is everything a worker needs to continue one member.
type Member struct {
	Run        *Run
	Trace      *Trace
	Cohort     string
	AdmittedAt time.Time
	Answer     *Answer
	Attempts   map[string]*Attempt
}

const (
	OutcomeRegression  = "regression"
	OutcomeImprovement = "improvement"
	OutcomeTie         = "tie"
	OutcomeUnresolved  = "unresolved"
	OutcomeCandFailure = "candidate_failure"
	OutcomeNotRun      = "not_run"
)

// Verdict is a member's terminal state.
type Verdict struct {
	Outcome string
	Reason  string
	Source  string // deterministic | judge | ""
	Codes   []string
	Detail  []byte // JSON; may hold sanitized text and expires with the payload
}

// Settlement closes an attempt.
type Settlement struct {
	Kind       string
	Status     string
	Actual     *int64 // nil keeps the reservation: usage is unknown
	ErrorClass string
	Result     *string
	Answer     *Answer // candidate attempts only
}

// TraceQuery selects traces for a replay plan.
type TraceQuery struct {
	From, To           time.Time
	StableRevision     string
	PolicyRevision     string
	Route              string
	Stream             *bool
	IncludeTransformed bool
	// MinRemaining excludes payloads that would expire during the run.
	MinRemaining time.Duration
}

type TraceMeta struct {
	ID           string
	InputDigest  string
	Fidelity     string
	SizeBucket   string
	RequestBytes int
	AnswerBytes  int
	ExpiresAt    time.Time
}

// MemberRow is one member joined with its trace and answer, for reports.
type MemberRow struct {
	TraceID    string
	Ordinal    int
	Cohort     string
	AdmittedAt time.Time
	Outcome    *string
	Reason     string
	Source     string
	Codes      []string
	Detail     []byte
	Trace      Trace
	Answer     *Answer
	Attempts   []Attempt
}

type Snapshot struct {
	BootID    string
	At        time.Time
	StartedAt time.Time
	Counters  []byte
}

type Calibration struct {
	CreatedAt     time.Time
	JudgeEndpoint string
	JudgeModel    string
	RubricDigest  string
	GoldenDigest  string
	Result        []byte
}
