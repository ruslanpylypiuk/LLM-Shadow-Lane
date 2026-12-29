package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

const schemaDir = "../../schemas/"

func compile(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	s, err := c.Compile(schemaDir + name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// check validates a YAML document as the JSON it stands for.
func check(t *testing.T, s *jsonschema.Schema, doc []byte) error {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(doc, &v); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return s.Validate(inst)
}

// yamlKeys lists the keys a struct accepts in YAML, by dotted path. A map
// with struct values is entered through "*".
func yamlKeys(t reflect.Type, prefix string, out map[string]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Map:
		yamlKeys(t.Elem(), prefix+"*.", out)
	case reflect.Struct:
		if t.PkgPath() != reflect.TypeFor[Config]().PkgPath() {
			return
		}
		for i := range t.NumField() {
			f := t.Field(i)
			key := strings.Split(f.Tag.Get("yaml"), ",")[0]
			if key == "-" || key == "" {
				continue
			}
			out[prefix+key] = true
			yamlKeys(f.Type, prefix+key+".", out)
		}
	}
}

// schemaKeys lists the properties a schema file declares, in the same form.
func schemaKeys(node map[string]any, prefix string, out map[string]bool) {
	if extra, ok := node["additionalProperties"].(map[string]any); ok {
		schemaKeys(extra, prefix+"*.", out)
	}
	props, _ := node["properties"].(map[string]any)
	for key, child := range props {
		out[prefix+key] = true
		if c, ok := child.(map[string]any); ok {
			schemaKeys(c, prefix+key+".", out)
		}
	}
}

func diff(a, b map[string]bool) []string {
	var missing []string
	for k := range a {
		if !b[k] {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	return missing
}

// The schemas are written by hand. This keeps them from drifting: a key
// added to a struct must be added to its schema, and the other way round.
func TestSchemasDeclareExactlyTheKeysTheStructsAccept(t *testing.T) {
	for name, typ := range map[string]reflect.Type{
		"config.v1alpha1.schema.json": reflect.TypeFor[Config](),
		"run.v1alpha1.schema.json":    reflect.TypeFor[Run](),
	} {
		raw, err := os.ReadFile(schemaDir + name)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		inGo, inSchema := map[string]bool{}, map[string]bool{}
		yamlKeys(typ, "", inGo)
		schemaKeys(doc, "", inSchema)
		if m := diff(inGo, inSchema); len(m) > 0 {
			t.Errorf("%s lacks keys the code accepts: %v", name, m)
		}
		if m := diff(inSchema, inGo); len(m) > 0 {
			t.Errorf("%s declares keys the code rejects: %v", name, m)
		}
	}
}

func TestExamplesMatchTheirSchemas(t *testing.T) {
	cfg, run := compile(t, "config.v1alpha1.schema.json"), compile(t, "run.v1alpha1.schema.json")
	files, err := filepath.Glob("../../examples/*/*.yaml")
	if err != nil || len(files) < 6 {
		t.Fatalf("found %d example files (%v)", len(files), err)
	}
	for _, f := range files {
		doc, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		// The replay example is a template the demo script fills in.
		doc = []byte(strings.NewReplacer("FROM", "2026-12-01T00:00:00Z", "TO", "2026-12-02T00:00:00Z", "MAXSPEND", "1000").Replace(string(doc)))
		s, parse := run, func() error { _, err := ParseRun(doc); return err }
		if filepath.Base(f) == "config.yaml" {
			s, parse = cfg, func() error { _, err := Parse(doc); return err }
		}
		if err := check(t, s, doc); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if err := parse(); err != nil {
			t.Errorf("%s is rejected by the code: %v", f, err)
		}
	}
}

func TestSchemasRejectWhatTheCodeRejects(t *testing.T) {
	const config = `
apiVersion: shadowlane.dev/v1alpha1
kind: Config
serving:
  stable: {baseURL: "http://vllm:8000", revision: q8}
`
	const run = `
apiVersion: shadowlane.dev/v1alpha1
kind: Run
metadata: {name: r1}
spec:
  mode: shadow
  candidate: {endpoint: cand, model: m, revision: c1}
  limits: {deadline: 1h, maxMembers: 100, requestsPerMinute: 60, maxOutputTokens: 100}
  prices: {revision: free}
`
	cases := []struct {
		name, schema, base, old, new string
	}{
		{"unknown key", "config", config, "kind: Config", "kind: Config\ncolour: blue"},
		{"credentials in a URL", "config", config, "http://vllm:8000", "http://user:pw@vllm:8000"},
		{"sample fraction above 1", "config", config, "kind: Config", "kind: Config\ncapture: {sampleFraction: 1.5}"},
		{"unknown mask detector", "config", config, "kind: Config", "kind: Config\ncapture: {mask: [names]}"},
		{"endpoint alias in capitals", "config", config, "kind: Config", "kind: Config\nendpoints: {Judge: {baseURL: \"http://j:1\"}}"},
		{"duration without a unit", "config", config, "kind: Config", "kind: Config\nworker: {lease: \"300\"}"},
		{"unknown mode", "run", run, "mode: shadow", "mode: canary"},
		{"no member limit", "run", run, "maxMembers: 100, ", ""},
		{"run name in capitals", "run", run, "name: r1", "name: R1"},
		{"judge output ceiling too low", "run", run, "prices:", "judge: {endpoint: j, model: m, maxOutputTokens: 4}\n  prices:"},
		{"regression limit of 100%", "run", run, "prices:", "advisoryPolicy: {maxRegressionRate: 1}\n  prices:"},
	}
	schemas := map[string]*jsonschema.Schema{"config": compile(t, "config.v1alpha1.schema.json"), "run": compile(t, "run.v1alpha1.schema.json")}
	for name, base := range map[string]string{"config": config, "run": run} {
		if err := check(t, schemas[name], []byte(base)); err != nil {
			t.Fatalf("the minimal %s must be valid: %v", name, err)
		}
	}
	for _, c := range cases {
		if !strings.Contains(c.base, c.old) {
			t.Fatalf("%s: the base document has no %q", c.name, c.old)
		}
		doc := []byte(strings.Replace(c.base, c.old, c.new, 1))
		if check(t, schemas[c.schema], doc) == nil {
			t.Errorf("%s: the schema accepts it", c.name)
		}
		var err error
		if c.schema == "config" {
			_, err = Parse(doc)
		} else {
			_, err = ParseRun(doc)
		}
		if err == nil {
			t.Errorf("%s: the code accepts it, so the case does not test the schema against the code", c.name)
		}
	}
}
