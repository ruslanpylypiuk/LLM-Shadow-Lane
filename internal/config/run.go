package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"time"
)

// Run is the document given to `shadowlane open`, `shadowlane replay`,
// `shadowlane import` or `shadowlane rescore`.
// It is frozen with a digest when the run starts.
type Run struct {
	APIVersion string      `yaml:"apiVersion" json:"apiVersion"`
	Kind       string      `yaml:"kind" json:"kind"`
	Metadata   RunMetadata `yaml:"metadata" json:"metadata"`
	Spec       RunSpec     `yaml:"spec" json:"spec"`
}

type RunMetadata struct {
	Name string `yaml:"name" json:"name"`
}

type RunSpec struct {
	Mode           string          `yaml:"mode" json:"mode"`
	Traffic        string          `yaml:"traffic" json:"traffic"`
	Source         *Source         `yaml:"source" json:"source,omitempty"`
	Imported       *Imported       `yaml:"imported" json:"imported,omitempty"`
	Rescored       *Rescored       `yaml:"rescored" json:"rescored,omitempty"`
	Candidate      Candidate       `yaml:"candidate" json:"candidate"`
	Judge          *Judge          `yaml:"judge" json:"judge,omitempty"`
	Limits         Limits          `yaml:"limits" json:"limits"`
	Prices         Prices          `yaml:"prices" json:"prices"`
	Seed           int64           `yaml:"seed" json:"seed"`
	NoiseFloorRun  string          `yaml:"noiseFloorRun" json:"noiseFloorRun,omitempty"`
	AdvisoryPolicy *AdvisoryPolicy `yaml:"advisoryPolicy" json:"advisoryPolicy,omitempty"`
}

type Source struct {
	From  time.Time `yaml:"from" json:"from"`
	To    time.Time `yaml:"to" json:"to"`
	Limit int       `yaml:"limit" json:"limit"`
	Route string    `yaml:"route" json:"route,omitempty"`
	// Stream restricts replay to streamed or non-streamed traces.
	Stream *bool `yaml:"stream" json:"stream,omitempty"`
	// IncludeTransformed adds traces changed by masking. They are reported as
	// a diagnostic cohort and never enter the primary comparison.
	IncludeTransformed bool `yaml:"includeTransformed" json:"includeTransformed,omitempty"`
}

// Imported describes pairs that another system produced. shadowlane called
// neither model, so what answered is whatever the operator declares here.
type Imported struct {
	StableRevision string `yaml:"stableRevision" json:"stableRevision"`
	// The import fills in the rest and freezes it with the spec, so a report
	// can say how much of the file it stands for.
	FileDigest string         `yaml:"-" json:"fileDigest,omitempty"`
	Lines      int            `yaml:"-" json:"lines,omitempty"`
	Skipped    map[string]int `yaml:"-" json:"skipped,omitempty"`
}

// Rescored names the sealed run whose answers this run scores again.
type Rescored struct {
	Run string `yaml:"run" json:"run"`
	// Filled in when the run is created and frozen with the spec.
	RunID      string `yaml:"-" json:"runId,omitempty"`
	Mode       string `yaml:"-" json:"mode,omitempty"`
	SpecDigest string `yaml:"-" json:"specDigest,omitempty"`
}

// AnswersGiven is true for a run that scores answers it is given and calls
// no candidate: an import, or a rescore of another run.
func (s RunSpec) AnswersGiven() bool { return s.Mode == "import" || s.Mode == "rescore" }

type Candidate struct {
	Endpoint  string    `yaml:"endpoint" json:"endpoint"`
	Model     string    `yaml:"model" json:"model"`
	Revision  string    `yaml:"revision" json:"revision"`
	Treatment Treatment `yaml:"treatment" json:"treatment"`
}

// Treatment is the complete list of things a run may change in a request.
type Treatment struct {
	SystemPrompt *string   `yaml:"systemPrompt" json:"systemPrompt,omitempty"`
	Decoding     *Decoding `yaml:"decoding" json:"decoding,omitempty"`
}

type Decoding struct {
	Temperature *float64 `yaml:"temperature" json:"temperature,omitempty"`
	TopP        *float64 `yaml:"topP" json:"topP,omitempty"`
	Seed        *int64   `yaml:"seed" json:"seed,omitempty"`
}

type Judge struct {
	Endpoint string `yaml:"endpoint" json:"endpoint"`
	Model    string `yaml:"model" json:"model"`
	// Rubric and GoldenSet name built-in sets ("default-v1", "v1") or files.
	// The CLI resolves them and stores the text and digests in the frozen spec.
	Rubric          string `yaml:"rubric" json:"rubric"`
	GoldenSet       string `yaml:"goldenSet" json:"goldenSet"`
	MaxOutputTokens int    `yaml:"maxOutputTokens" json:"maxOutputTokens"`
	// StructuredOutput asks the judge server to constrain the reply to the
	// verdict schema (response_format json_schema). Small models otherwise
	// add text around the object, which the strict parser counts as invalid.
	StructuredOutput bool   `yaml:"structuredOutput" json:"structuredOutput,omitempty"`
	RubricText       string `yaml:"-" json:"rubricText,omitempty"`
	RubricDigest     string `yaml:"-" json:"rubricDigest,omitempty"`
	GoldenDigest     string `yaml:"-" json:"goldenDigest,omitempty"`
}

type Limits struct {
	Deadline          Duration `yaml:"deadline" json:"deadline"`
	MaxMembers        int      `yaml:"maxMembers" json:"maxMembers"`
	Concurrency       int      `yaml:"concurrency" json:"concurrency"`
	RequestsPerMinute int      `yaml:"requestsPerMinute" json:"requestsPerMinute"`
	MaxOutputTokens   int      `yaml:"maxOutputTokens" json:"maxOutputTokens"`
	MaxSpendMicroUSD  int64    `yaml:"maxSpendMicroUSD" json:"maxSpendMicroUSD"`
}

// Price is a flat tariff in USD per million tokens, which is the same number
// as micro-USD per token.
type Price struct {
	InputUSDPerMTok  float64 `yaml:"inputUSDPerMTok" json:"inputUSDPerMTok"`
	OutputUSDPerMTok float64 `yaml:"outputUSDPerMTok" json:"outputUSDPerMTok"`
}

// MicroUSD prices a call, rounding up so a reservation is never short.
func (p Price) MicroUSD(inputTokens, outputTokens int) int64 {
	return int64(math.Ceil(float64(inputTokens)*p.InputUSDPerMTok + float64(outputTokens)*p.OutputUSDPerMTok))
}

type Prices struct {
	Revision  string `yaml:"revision" json:"revision"`
	Stable    Price  `yaml:"stable" json:"stable"`
	Candidate Price  `yaml:"candidate" json:"candidate"`
	Judge     Price  `yaml:"judge" json:"judge"`
}

type AdvisoryPolicy struct {
	MaxRegressionRate float64 `yaml:"maxRegressionRate" json:"maxRegressionRate"`
	// RelativeToNoiseFloor makes MaxRegressionRate a limit on how far the
	// regression rate may exceed the A/A run's rate, not on the rate itself.
	RelativeToNoiseFloor bool     `yaml:"relativeToNoiseFloor" json:"relativeToNoiseFloor,omitempty"`
	Confidence           float64  `yaml:"confidence" json:"confidence"`
	MinCoverage          float64  `yaml:"minCoverage" json:"minCoverage"`
	MinJudgeAgreement    float64  `yaml:"minJudgeAgreement" json:"minJudgeAgreement"`
	MaxP95TTFTIncreaseMs *float64 `yaml:"maxP95TTFTIncreaseMs" json:"maxP95TTFTIncreaseMs,omitempty"`
	MaxCostIncreasePct   *float64 `yaml:"maxCostIncreasePct" json:"maxCostIncreasePct,omitempty"`
}

func LoadRun(path string) (*Run, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRun(data)
}

func ParseRun(data []byte) (*Run, error) {
	r := &Run{}
	if err := decodeStrict(data, r); err != nil {
		return nil, fmt.Errorf("run: %w", err)
	}
	s := &r.Spec
	// A rescore takes its traffic from the run it scores again.
	if s.Mode != "rescore" {
		def(&s.Traffic, "real")
	}
	defInt(&s.Limits.Concurrency, 1)
	if s.Judge != nil {
		def(&s.Judge.Rubric, "default-v1")
		def(&s.Judge.GoldenSet, "v1")
		defInt(&s.Judge.MaxOutputTokens, 200)
	}
	if p := s.AdvisoryPolicy; p != nil && p.Confidence == 0 {
		p.Confidence = 0.95
	}
	if err := r.Validate(); err != nil {
		return nil, fmt.Errorf("run: %w", err)
	}
	return r, nil
}

// Validate rejects any run without finite limits. Runs may be free; they may
// not be unbounded.
func (r *Run) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if r.APIVersion != APIVersion || r.Kind != "Run" {
		add("apiVersion/kind must be %s/Run", APIVersion)
	}
	if !aliasRE.MatchString(r.Metadata.Name) {
		add("metadata.name must be a lowercase DNS label")
	}
	s := r.Spec
	switch s.Mode {
	case "shadow":
		if s.Source != nil {
			add("spec.source is only valid for replay")
		}
	case "replay":
		switch {
		case s.Source == nil:
			add("spec.source is required for replay")
		case !s.Source.From.Before(s.Source.To):
			add("spec.source: from must be before to")
		case s.Source.Limit < 1:
			add("spec.source.limit must be at least 1")
		}
	case "import":
		if s.Source != nil {
			add("spec.source is only valid for replay")
		}
		if s.Imported == nil || s.Imported.StableRevision == "" {
			add("spec.imported.stableRevision is required for import: name what produced the stable answers")
		}
	case "rescore":
		if s.Source != nil {
			add("spec.source is only valid for replay")
		}
		if s.Rescored == nil || !aliasRE.MatchString(s.Rescored.Run) {
			add("spec.rescored.run is required for rescore: name the sealed run whose answers to score again")
		}
	default:
		add("spec.mode must be shadow, replay, import or rescore")
	}
	if s.Imported != nil && s.Mode != "import" {
		add("spec.imported is only valid for import")
	}
	if s.Rescored != nil && s.Mode != "rescore" {
		add("spec.rescored is only valid for rescore")
	}
	switch {
	case s.Mode == "rescore":
		if s.Traffic != "" {
			add("spec.traffic: a rescore takes the traffic of the run it scores again")
		}
	case s.Traffic != "real" && s.Traffic != "synthetic" && s.Traffic != "fixture":
		add("spec.traffic must be real, synthetic or fixture")
	}
	c := s.Candidate
	switch {
	case s.Mode == "rescore":
		if c != (Candidate{}) {
			add("spec.candidate: a rescore takes the candidate of the run it scores again")
		}
	case s.Mode == "import":
		// An imported run calls no candidate, so an endpoint or a treatment
		// here would describe something that did not happen.
		if c.Endpoint != "" || c.Treatment != (Treatment{}) || c.Model == "" || c.Revision == "" {
			add("spec.candidate: import needs model and revision, and takes no endpoint or treatment")
		}
	case !aliasRE.MatchString(c.Endpoint) || c.Model == "" || c.Revision == "":
		add("spec.candidate: endpoint alias, model and revision are required")
	}
	if j := s.Judge; j != nil {
		if !aliasRE.MatchString(j.Endpoint) || j.Model == "" {
			add("spec.judge: endpoint alias and model are required")
		}
		if j.MaxOutputTokens < 16 || j.MaxOutputTokens > 4096 {
			add("spec.judge.maxOutputTokens must be 16..4096")
		}
	}
	l := s.Limits
	if l.Deadline.D() <= 0 || l.Deadline.D() > 30*24*time.Hour {
		add("spec.limits.deadline must be positive and at most 720h")
	}
	if l.MaxMembers < 1 || l.MaxMembers > 1_000_000 {
		add("spec.limits.maxMembers must be 1..1000000")
	}
	if l.Concurrency < 1 || l.Concurrency > 64 {
		add("spec.limits.concurrency must be 1..64")
	}
	if l.RequestsPerMinute < 1 {
		add("spec.limits.requestsPerMinute must be at least 1")
	}
	switch {
	case s.AnswersGiven():
		if l.MaxOutputTokens != 0 {
			add("spec.limits.maxOutputTokens limits candidate calls, and %s makes none", s.Mode)
		}
	case l.MaxOutputTokens < 1 || l.MaxOutputTokens > 65536:
		add("spec.limits.maxOutputTokens must be 1..65536")
	}
	if l.MaxSpendMicroUSD < 0 {
		add("spec.limits.maxSpendMicroUSD must not be negative")
	}
	if s.Prices.Revision == "" {
		add("spec.prices.revision is required, even when every price is zero")
	}
	for name, p := range map[string]Price{"stable": s.Prices.Stable, "candidate": s.Prices.Candidate, "judge": s.Prices.Judge} {
		if p.InputUSDPerMTok < 0 || p.OutputUSDPerMTok < 0 {
			add("spec.prices.%s must not be negative", name)
		}
	}
	if s.AnswersGiven() && (s.Prices.Stable != (Price{}) || s.Prices.Candidate != (Price{})) {
		add("spec.prices: %s prices only the judge, since it makes no other call", s.Mode)
	}
	paid := s.Prices.Candidate != (Price{}) || s.Prices.Judge != (Price{})
	if paid && l.MaxSpendMicroUSD == 0 {
		add("spec.limits.maxSpendMicroUSD is required when candidate or judge prices are non-zero")
	}
	if s.NoiseFloorRun != "" && !aliasRE.MatchString(s.NoiseFloorRun) {
		add("spec.noiseFloorRun must be a run name")
	}
	if p := s.AdvisoryPolicy; p != nil {
		if p.MaxRegressionRate <= 0 || p.MaxRegressionRate >= 1 {
			add("spec.advisoryPolicy.maxRegressionRate must be between 0 and 1")
		}
		if p.Confidence != 0.90 && p.Confidence != 0.95 && p.Confidence != 0.99 {
			add("spec.advisoryPolicy.confidence must be 0.90, 0.95 or 0.99")
		}
		if p.RelativeToNoiseFloor && s.NoiseFloorRun == "" {
			add("spec.advisoryPolicy.relativeToNoiseFloor needs spec.noiseFloorRun")
		}
		if p.MinCoverage < 0 || p.MinCoverage > 1 || p.MinJudgeAgreement < 0 || p.MinJudgeAgreement > 1 {
			add("spec.advisoryPolicy: minCoverage and minJudgeAgreement must be between 0 and 1")
		}
	}
	return errors.Join(errs...)
}
