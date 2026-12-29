package privacy

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
)

var all = NewPolicy([]string{"email", "phone", "card", "iban", "ip", "jwt"}, []string{"secret"})

func TestTextMasksConsistently(t *testing.T) {
	s := all.NewSession()
	out := s.Text("Mail ann@example.com and bob@example.org, then ann@example.com again.")
	want := "Mail <EMAIL_1> and <EMAIL_2>, then <EMAIL_1> again."
	if out != want {
		t.Fatalf("got %q", out)
	}
	if got := s.Text("reply to ann@example.com"); got != "reply to <EMAIL_1>" {
		t.Fatalf("mapping must persist across fields: %q", got)
	}
	if !s.Changed() {
		t.Fatal("Changed must be true")
	}
}

func TestDetectors(t *testing.T) {
	cases := map[string]string{
		"card 4111 1111 1111 1111 ok":                 "card <CARD_1> ok",
		"card 4111 1111 1111 1112 fails luhn":         "card 4111 1111 1111 1112 fails luhn",
		"iban GB82 WEST 1234 5698 7654 32 ok":         "iban <IBAN_1> ok",
		"iban GB82 WEST 1234 5698 7654 33 bad":        "iban GB82 WEST 1234 5698 7654 33 bad",
		"host 10.0.12.255 up":                         "host <IP_1> up",
		"version 1.2.3.400 is not an ip":              "version 1.2.3.400 is not an ip",
		"call +380 44 123 45 67 now":                  "call <PHONE_1> now",
		"call (415) 555-0132 now":                     "call <PHONE_1> now",
		"order 12345 on 2026-12-29 is not a phone":    "order 12345 on 2026-12-29 is not a phone",
		"tok eyJhbGciOi.eyJzdWIiOiIx.SflKxwRJSM here": "tok <JWT_1> here",
	}
	for in, want := range cases {
		s := all.NewSession()
		if got := s.Text(in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestSecretsAreFlagged(t *testing.T) {
	for _, in := range []string{
		"use sk-abcdefghijklmnopqrstuvwx",
		"AKIAIOSFODNN7EXAMPLE",
		"-----BEGIN RSA PRIVATE KEY-----",
		"password = hunter2hunter2",
		`{"api_key": "abcdefgh12345678"}`,
	} {
		s := all.NewSession()
		s.Text(in)
		if !s.Secret() {
			t.Errorf("secret not flagged: %q", in)
		}
	}
	s := all.NewSession()
	s.Text("the password policy requires 12 characters")
	if s.Secret() {
		t.Error("prose about passwords is not a secret")
	}
}

func TestUntouchedRequestKeepsItsBytes(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"What is 2+2?"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"calc","arguments":"{\"a\": 2,  \"b\": 2}"}}]}],"tools":[{"type":"function","function":{"name":"calc","parameters":{"type":"object","properties":{"a":{"type":"number"}}}}}]}`
	req, _, err := chat.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(req)
	s := all.NewSession()
	s.Request(req)
	after, _ := json.Marshal(req)
	if s.Changed() || string(before) != string(after) {
		t.Fatalf("a request with nothing to mask must not change:\n%s\n%s", before, after)
	}
}

func TestRequestMasksEveryField(t *testing.T) {
	const canary = "canary@leak.example"
	body := `{"model":"m","messages":[
	  {"role":"system","content":"contact ` + canary + `"},
	  {"role":"user","content":[{"type":"text","text":"me: ` + canary + `"}]},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"send","arguments":"{\"to\":\"` + canary + `\"}"}}]},
	  {"role":"tool","tool_call_id":"1","content":"sent to ` + canary + `"}],
	  "tools":[{"type":"function","function":{"name":"send","description":"default ` + canary + `","parameters":{"type":"object","properties":{"to":{"type":"string","default":"` + canary + `"}}}}}],
	  "response_format":{"type":"json_schema","json_schema":{"name":"x","schema":{"description":"` + canary + `"}}},
	  "stop":["` + canary + `"]}`
	req, _, err := chat.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	s := all.NewSession()
	s.Request(req)
	ans := chat.Answer{Content: "ok " + canary, ToolCalls: []chat.ToolCall{{Function: chat.FunctionCall{Name: "send", Arguments: `{"to":"` + canary + `"}`}}}}
	s.Answer(&ans)
	out := chat.Marshal(struct {
		R *chat.Request
		A chat.Answer
	}{req, ans})
	if strings.Contains(string(out), canary) {
		t.Fatalf("canary survived: %s", out)
	}
	if n := strings.Count(string(out), "<EMAIL_1>"); n != 10 {
		t.Fatalf("expected 10 masked fields, got %d: %s", n, out)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(ans.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("masked arguments must stay valid JSON: %v", err)
	}
}

func TestNumericLeafIsMasked(t *testing.T) {
	s := all.NewSession()
	out := s.jsonText(`{"card":4111111111111111,"n":3}`)
	if out != `{"card":"<CARD_1>","n":3}` {
		t.Fatalf("got %s", out)
	}
}
