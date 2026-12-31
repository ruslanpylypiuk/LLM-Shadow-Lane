// Package config loads and validates the deployment config and run specs.
// Unknown keys are rejected: a typo in a limit must not become "no limit".
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const APIVersion = "shadowlane.dev/v1alpha1"

// Duration is a time.Duration written as a Go duration string ("168h").
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}

func (d Duration) D() time.Duration { return time.Duration(d) }

type Config struct {
	APIVersion string              `yaml:"apiVersion"`
	Kind       string              `yaml:"kind"`
	Serving    Serving             `yaml:"serving"`
	Capture    Capture             `yaml:"capture"`
	Worker     Worker              `yaml:"worker"`
	Endpoints  map[string]Endpoint `yaml:"endpoints"`
}

type Serving struct {
	Listen                string   `yaml:"listen"`
	AdminListen           string   `yaml:"adminListen"`
	Route                 string   `yaml:"route"`
	Stable                Stable   `yaml:"stable"`
	Timeouts              Timeouts `yaml:"timeouts"`
	PassthroughOtherPaths *bool    `yaml:"passthroughOtherPaths"`
	InjectStreamUsage     bool     `yaml:"injectStreamUsage"`
}

type Stable struct {
	BaseURL  string `yaml:"baseURL"`
	Revision string `yaml:"revision"`
}

type Timeouts struct {
	Connect        Duration `yaml:"connect"`
	ResponseHeader Duration `yaml:"responseHeader"`
	StreamIdle     Duration `yaml:"streamIdle"`
}

type Capture struct {
	Enabled        bool      `yaml:"enabled"`
	SampleFraction float64   `yaml:"sampleFraction"`
	SamplingSeed   int64     `yaml:"samplingSeed"`
	OptOutHeader   string    `yaml:"optOutHeader"`
	Slots          Slots     `yaml:"slots"`
	Workers        int       `yaml:"workers"`
	PolicyRevision string    `yaml:"policyRevision"`
	Mask           []string  `yaml:"mask"`
	DropOn         []string  `yaml:"dropOn"`
	Retention      Retention `yaml:"retention"`
}

type Slots struct {
	Count         int `yaml:"count"`
	RequestBytes  int `yaml:"requestBytes"`
	ResponseBytes int `yaml:"responseBytes"`
}

type Retention struct {
	Payloads   Duration `yaml:"payloads"`
	Aggregates Duration `yaml:"aggregates"`
}

type Worker struct {
	AdminListen string   `yaml:"adminListen"`
	Concurrency int      `yaml:"concurrency"`
	Lease       Duration `yaml:"lease"`
}

type Endpoint struct {
	BaseURL        string   `yaml:"baseURL"`
	CredentialFile string   `yaml:"credentialFile"`
	External       bool     `yaml:"external"`
	Timeout        Duration `yaml:"timeout"`
}

var (
	aliasRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	maskKinds   = map[string]bool{"email": true, "phone": true, "card": true, "iban": true, "ip": true, "jwt": true}
	dropOnKinds = map[string]bool{"secret": true}
)

func decodeStrict(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(out)
}

// Load reads, defaults and validates a deployment config.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

func Parse(data []byte) (*Config, error) {
	c := &Config{}
	if err := decodeStrict(data, c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.defaults()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return c, nil
}

func (c *Config) defaults() {
	s := &c.Serving
	def(&s.Listen, ":8080")
	def(&s.AdminListen, ":9090")
	def(&s.Route, "chat")
	defDur(&s.Timeouts.Connect, 2*time.Second)
	defDur(&s.Timeouts.ResponseHeader, 10*time.Minute)
	defDur(&s.Timeouts.StreamIdle, 120*time.Second)
	if s.PassthroughOtherPaths == nil {
		t := true
		s.PassthroughOtherPaths = &t
	}
	cp := &c.Capture
	def(&cp.OptOutHeader, "X-Shadowlane-Opt-Out")
	def(&cp.PolicyRevision, "p1")
	defInt(&cp.Slots.Count, 64)
	defInt(&cp.Slots.RequestBytes, 64<<10)
	defInt(&cp.Slots.ResponseBytes, 256<<10)
	defInt(&cp.Workers, 2)
	if cp.Mask == nil {
		cp.Mask = []string{"email", "phone", "card", "iban", "ip", "jwt"}
	}
	if cp.DropOn == nil {
		cp.DropOn = []string{"secret"}
	}
	defDur(&cp.Retention.Payloads, 7*24*time.Hour)
	defDur(&cp.Retention.Aggregates, 30*24*time.Hour)
	w := &c.Worker
	def(&w.AdminListen, ":9090")
	defInt(&w.Concurrency, 1)
	defDur(&w.Lease, 5*time.Minute)
	for name, e := range c.Endpoints {
		defDur(&e.Timeout, 120*time.Second)
		c.Endpoints[name] = e
	}
}

func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.APIVersion != APIVersion || c.Kind != "Config" {
		add("apiVersion/kind must be %s/Config", APIVersion)
	}
	if err := checkURL(c.Serving.Stable.BaseURL, false); err != nil {
		add("serving.stable.baseURL: %v", err)
	}
	if strings.HasPrefix(c.Serving.Route, "import/") {
		add("serving.route must not start with import/: that prefix marks imported pairs")
	}
	if c.Serving.Stable.Revision == "" {
		add("serving.stable.revision is required: reports must name what was compared")
	}
	cp := c.Capture
	if cp.SampleFraction < 0 || cp.SampleFraction > 1 {
		add("capture.sampleFraction must be between 0 and 1")
	}
	if cp.Slots.Count < 1 || cp.Slots.Count > 4096 || cp.Slots.RequestBytes < 1024 || cp.Slots.ResponseBytes < 1024 {
		add("capture.slots: count must be 1..4096 and byte caps at least 1024")
	}
	if total := int64(cp.Slots.Count) * int64(cp.Slots.RequestBytes+cp.Slots.ResponseBytes); total > 1<<30 {
		add("capture.slots: %d bytes of preallocated capture memory exceeds 1 GiB", total)
	}
	for _, m := range cp.Mask {
		if !maskKinds[m] {
			add("capture.mask: unknown detector %q", m)
		}
	}
	for _, m := range cp.DropOn {
		if !dropOnKinds[m] {
			add("capture.dropOn: unknown detector %q", m)
		}
	}
	if cp.Retention.Payloads.D() <= 0 || cp.Retention.Aggregates.D() < cp.Retention.Payloads.D() {
		add("capture.retention: payloads must be positive and no longer than aggregates")
	}
	if c.Worker.Concurrency < 1 || c.Worker.Concurrency > 64 {
		add("worker.concurrency must be 1..64")
	}
	for name, e := range c.Endpoints {
		if !aliasRE.MatchString(name) {
			add("endpoints: alias %q must be a lowercase DNS label", name)
		}
		if err := checkURL(e.BaseURL, e.External); err != nil {
			add("endpoints.%s.baseURL: %v", name, err)
		}
	}
	return errors.Join(errs...)
}

// checkURL rejects URLs that carry credentials, and plain HTTP for endpoints
// declared external.
func checkURL(raw string, requireTLS bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an http or https URL with a host")
	}
	if u.User != nil {
		return errors.New("must not contain credentials; use credentialFile")
	}
	if requireTLS && u.Scheme != "https" {
		return errors.New("an external endpoint must use https")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must not contain a query or fragment")
	}
	return nil
}

// Credential reads an endpoint's bearer token. An empty path means none.
func (e Endpoint) Credential() (string, error) {
	if e.CredentialFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(e.CredentialFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func def(p *string, v string) {
	if *p == "" {
		*p = v
	}
}

func defInt(p *int, v int) {
	if *p == 0 {
		*p = v
	}
}

func defDur(p *Duration, v time.Duration) {
	if *p == 0 {
		*p = Duration(v)
	}
}

// Digest returns a stable SHA-256 of a JSON-serializable value.
func Digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
