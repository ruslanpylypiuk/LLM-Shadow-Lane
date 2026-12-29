// Package fixture is a deterministic OpenAI-compatible server and a synthetic
// prompt corpus. It proves plumbing: nothing it produces is evidence about a
// real model.
package fixture

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"

	"github.com/ruslanpylypiuk/LLM-Shadow-Lane/internal/chat"
)

// Case is one synthetic request with its reference answer.
type Case struct {
	ID      string       `json:"id"`
	Kind    string       `json:"kind"` // text | json | tool | pii
	Request chat.Request `json:"request"`
	Answer  chat.Answer  `json:"answer"`
}

// Prompt is the last user message, which identifies the case to the server.
func (c Case) Prompt() string { return lastUser(c.Request.Messages) }

func lastUser(msgs []chat.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content.String()
		}
	}
	return ""
}

var (
	cities    = []string{"Kyiv", "Lisbon", "Osaka", "Nairobi", "Reykjavik", "Lima", "Tallinn", "Hanoi"}
	countries = []struct{ country, capital string }{
		{"Ukraine", "Kyiv"}, {"Portugal", "Lisbon"}, {"Japan", "Tokyo"}, {"Kenya", "Nairobi"},
		{"Iceland", "Reykjavik"}, {"Peru", "Lima"}, {"Estonia", "Tallinn"}, {"Vietnam", "Hanoi"},
	}
	priorities = []string{"low", "normal", "high"}
	severities = []string{"minor", "major", "critical"}
)

const orderSchema = `{"type":"object","properties":{"order_id":{"type":"string"},"quantity":{"type":"integer","minimum":1},"priority":{"type":"string","enum":["low","normal","high"]}},"required":["order_id","quantity","priority"],"additionalProperties":false}`

var tools = []chat.Tool{
	{Type: "function", Function: &chat.FunctionDef{
		Name: "get_weather", Description: "Current weather for a city.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"},"unit":{"type":"string","enum":["celsius","fahrenheit"]}},"required":["city","unit"],"additionalProperties":false}`),
	}},
	{Type: "function", Function: &chat.FunctionDef{
		Name: "create_ticket", Description: "Open a support ticket.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"},"severity":{"type":"string","enum":["minor","major","critical"]}},"required":["title","severity"],"additionalProperties":false}`),
	}},
}

func user(text string) []chat.Message {
	return []chat.Message{
		{Role: "system", Content: chat.Content{Text: "You are a concise assistant."}},
		{Role: "user", Content: chat.Content{Text: text}},
	}
}

func toolCall(name string, args any) chat.Answer {
	return chat.Answer{
		ToolCalls:    []chat.ToolCall{{ID: "call_" + name, Type: "function", Function: chat.FunctionCall{Name: name, Arguments: string(chat.Marshal(args))}}},
		FinishReason: "tool_calls",
	}
}

// Corpus generates n cases from a seed. The mix is fixed by position: of
// every ten cases, four are text, three JSON, two tool calls and one carries
// synthetic PII. Every second case is streamed.
func Corpus(seed uint64, n int) []Case {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	cases := make([]Case, 0, n)
	for i := range n {
		c := Case{ID: fmt.Sprintf("c-%03d", i)}
		req := chat.Request{Model: "fixture", Stream: i%2 == 1}
		switch i % 10 {
		case 0, 3, 6, 8:
			c.Kind = "text"
			if rng.IntN(2) == 0 {
				a, b := rng.IntN(900)+100, rng.IntN(900)+100
				req.Messages = user(fmt.Sprintf("Task %d. What is %d + %d? Reply with the number only.", i, a, b))
				c.Answer = chat.Answer{Content: fmt.Sprint(a + b), FinishReason: "stop"}
			} else {
				k := countries[rng.IntN(len(countries))]
				req.Messages = user(fmt.Sprintf("Task %d. What is the capital of %s? Reply with the city name only.", i, k.country))
				c.Answer = chat.Answer{Content: k.capital, FinishReason: "stop"}
			}
		case 1, 4, 7:
			c.Kind = "json"
			id := fmt.Sprintf("ORD-%05d", rng.IntN(100000))
			qty, prio := rng.IntN(40)+1, priorities[rng.IntN(len(priorities))]
			req.Messages = user(fmt.Sprintf("Task %d. Extract the order as JSON. The customer wants %d units, order %s, %s priority.", i, qty, id, prio))
			req.ResponseFormat = json.RawMessage(`{"type":"json_schema","json_schema":{"name":"order","strict":true,"schema":` + orderSchema + `}}`)
			c.Answer = chat.Answer{
				Content:      string(chat.Marshal(map[string]any{"order_id": id, "quantity": qty, "priority": prio})),
				FinishReason: "stop",
			}
		case 2, 5:
			c.Kind = "tool"
			req.Tools = tools
			if rng.IntN(2) == 0 {
				city := cities[rng.IntN(len(cities))]
				req.Messages = user(fmt.Sprintf("Task %d. What is the weather in %s in celsius?", i, city))
				c.Answer = toolCall("get_weather", map[string]any{"city": city, "unit": "celsius"})
			} else {
				sev := severities[rng.IntN(len(severities))]
				title := fmt.Sprintf("Checkout fails for cart %d", rng.IntN(9000)+1000)
				req.Messages = user(fmt.Sprintf("Task %d. Open a %s ticket titled %q.", i, sev, title))
				c.Answer = toolCall("create_ticket", map[string]any{"title": title, "severity": sev})
			}
		default:
			c.Kind = "pii"
			email := fmt.Sprintf("user%d@example.com", rng.IntN(9000)+1000)
			req.Messages = user(fmt.Sprintf("Task %d. Draft a one-line reply to %s confirming the refund.", i, email))
			c.Answer = chat.Answer{Content: fmt.Sprintf("Hello, your refund is confirmed. A receipt was sent to %s.", email), FinishReason: "stop"}
		}
		c.Request = req
		cases = append(cases, c)
	}
	return cases
}
