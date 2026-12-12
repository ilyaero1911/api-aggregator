package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/apierr"
	"github.com/ilyaero1911/api-aggregator/billing"
	"github.com/ilyaero1911/api-aggregator/routing"
)

const toolDefinition = `[{"type":"function","function":{"name":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]`

func TestToolConversationAcrossProviders(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "gemini", "gigachat"} {
		for _, stream := range []bool{false, true} {
			name := provider
			if stream {
				name += "/stream"
			}
			t.Run(name, func(t *testing.T) {
				var requests atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					round := requests.Add(1)
					raw, _ := io.ReadAll(r.Body)
					var body map[string]any
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					if round == 2 {
						assertToolResult(t, provider, body)
					}
					respondToolFixture(w, provider, stream, round == 2)
				}))
				defer upstream.Close()
				svc, _, ledger := testService(nil)
				svc.BodyLimit = 1 << 20
				svc.CallTimeout = time.Second
				svc.Routes = routing.NewRegistry(routing.Endpoint{ID: "ep", Model: "gpt", Provider: provider, Tools: true, Priority: 1, Weight: 1})
				svc.Router = routing.NewRouter(svc.Routes, time.Now)
				svc.Router.Retry.MaxAttempts = 1
				client := adapters.ChatHTTP{Provider: provider, BaseURL: upstream.URL, APIKey: "fixture-key", Client: upstream.Client()}
				svc.Chat = func(ctx context.Context, _ routing.Endpoint, r adapters.ChatRequest, emit func(adapters.ChatDelta) error) (adapters.Reply, error) {
					return client.Call(ctx, r, emit)
				}
				body := `{"model":"gpt","messages":[{"role":"user","content":"Погода?"}],"tools":` + toolDefinition + `}`
				if stream {
					body = strings.TrimSuffix(body, "}") + `,"stream":true,"stream_options":{"include_usage":true}}`
				}
				first := call(svc, "POST", "/v1/chat/completions", "secret", "round1", body)
				if first.Code != 200 {
					t.Fatal(first.Code, first.Body.String())
				}
				var calls []adapters.ToolCall
				if stream {
					reply, err := adapters.ReadToolStream("openai", strings.NewReader(first.Body.String()), nil)
					if err != nil {
						t.Fatal(err, first.Body.String())
					}
					calls = reply.ToolCalls
				} else {
					var out chatResponse
					if err := json.Unmarshal(first.Body.Bytes(), &out); err != nil {
						t.Fatal(err)
					}
					if out.Object != "chat.completion" || out.Choices[0].FinishReason != "tool_calls" {
						t.Fatal(first.Body.String())
					}
					calls = out.Choices[0].Message.ToolCalls
				}
				if len(calls) != 1 || calls[0].Function.Name != "weather" || calls[0].Function.Arguments != `{"city":"Москва"}` {
					t.Fatal(calls)
				}
				callsRaw, _ := json.Marshal(calls)
				callID, _ := json.Marshal(calls[0].ID)
				secondBody := `{"model":"gpt","tools":` + toolDefinition + `,"messages":[{"role":"user","content":"Погода?"},{"role":"assistant","content":null,"tool_calls":` + string(callsRaw) + `},{"role":"tool","tool_call_id":` + string(callID) + `,"content":"20 C"}]}`
				second := call(svc, "POST", "/v1/chat/completions", "secret", "round2", secondBody)
				if second.Code != 200 || !strings.Contains(second.Body.String(), "20 C") || requests.Load() != 2 || ledger.Revenue() != 2*billing.Kopeck || !ledger.Balanced() {
					t.Fatal(second.Code, second.Body.String(), requests.Load(), ledger.Revenue())
				}
			})
		}
	}
}

func TestToolStreamFailureDoesNotRetry(t *testing.T) {
	svc, _, ledger := testService(nil)
	svc.BodyLimit = 1 << 20
	svc.Routes.Upsert(routing.Endpoint{ID: "ep1", Model: "gpt", Provider: "mock", Tools: true, Priority: 1})
	svc.Routes.Upsert(routing.Endpoint{ID: "ep2", Model: "gpt", Provider: "backup", Tools: true, Priority: 2})
	svc.Router.Retry.MaxAttempts = 3
	calls := 0
	svc.Chat = func(_ context.Context, _ routing.Endpoint, _ adapters.ChatRequest, emit func(adapters.ChatDelta) error) (adapters.Reply, error) {
		calls++
		if err := emit(adapters.ChatDelta{ToolCalls: []adapters.ToolDelta{{Index: 0, ID: "a", Type: "function", Function: adapters.CalledFunction{Name: "weather", Arguments: `{`}}}}); err != nil {
			return adapters.Reply{}, err
		}
		return adapters.Reply{}, apierr.New(apierr.ProviderError, "upstream disconnected")
	}
	rec := call(svc, "POST", "/v1/chat/completions", "secret", "broken", `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"a"}],"tools":`+toolDefinition+`}`)
	if rec.Code != 200 || calls != 1 || !strings.Contains(rec.Body.String(), `"error"`) || strings.Contains(rec.Body.String(), "[DONE]") || ledger.Revenue() != billing.Kopeck || !ledger.Balanced() {
		t.Fatal(rec.Code, calls, rec.Body.String(), ledger.Revenue())
	}
}

func TestToolProviderFailureReleasesHold(t *testing.T) {
	svc, _, ledger := testService(nil)
	svc.BodyLimit = 1 << 20
	svc.Routes.Upsert(routing.Endpoint{ID: "ep1", Model: "gpt", Provider: "mock", Tools: true, Priority: 1})
	svc.Chat = func(context.Context, routing.Endpoint, adapters.ChatRequest, func(adapters.ChatDelta) error) (adapters.Reply, error) {
		return adapters.Reply{}, apierr.New(apierr.ProviderError, "upstream")
	}
	before := ledger.Wallet("acc")
	rec := call(svc, "POST", "/v1/chat/completions", "secret", "failed", `{"model":"gpt","messages":[{"role":"user","content":"a"}],"tools":`+toolDefinition+`}`)
	if rec.Code != 502 || ledger.Wallet("acc") != before || ledger.Revenue() != 0 || !ledger.Balanced() {
		t.Fatal(rec.Code, ledger.Wallet("acc"), before)
	}
}

func assertToolResult(t *testing.T, provider string, body map[string]any) {
	t.Helper()
	var rows []any
	if provider == "gemini" {
		rows = body["contents"].([]any)
	} else {
		rows = body["messages"].([]any)
	}
	last := rows[len(rows)-1].(map[string]any)
	switch provider {
	case "openai":
		if last["role"] != "tool" || last["tool_call_id"] != "a" || last["content"] != "20 C" {
			t.Error(last)
		}
	case "anthropic":
		result := last["content"].([]any)[0].(map[string]any)
		if last["role"] != "user" || result["type"] != "tool_result" || result["tool_use_id"] != "a" || result["content"] != "20 C" {
			t.Error(last)
		}
	case "gemini":
		result := last["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
		if result["name"] != "weather" || result["id"] != "a" || result["response"].(map[string]any)["result"] != "20 C" {
			t.Error(last)
		}
	case "gigachat":
		if last["role"] != "function" || last["name"] != "weather" || last["content"] != "20 C" {
			t.Error(last)
		}
	}
}

func respondToolFixture(w http.ResponseWriter, provider string, stream, final bool) {
	if !stream || final {
		w.Header().Set("Content-Type", "application/json")
		text := ""
		if final {
			text = "20 C"
		}
		switch provider {
		case "openai", "gigachat":
			message := map[string]any{"role": "assistant", "content": text}
			finish := "stop"
			if !final {
				finish = "tool_calls"
				if provider == "gigachat" {
					message["function_call"] = map[string]any{"name": "weather", "arguments": map[string]any{"city": "Москва"}}
					finish = "function_call"
				} else {
					message["tool_calls"] = []any{map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "weather", "arguments": `{"city":"Москва"}`}}}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message, "finish_reason": finish}}, "usage": map[string]int{"prompt_tokens": 3, "completion_tokens": 2}})
		case "anthropic":
			content := []any{map[string]any{"type": "text", "text": text}}
			stop := "end_turn"
			if !final {
				content = []any{map[string]any{"type": "tool_use", "id": "a", "name": "weather", "input": map[string]any{"city": "Москва"}}}
				stop = "tool_use"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"content": content, "stop_reason": stop, "usage": map[string]int{"input_tokens": 3, "output_tokens": 2}})
		case "gemini":
			parts := []any{map[string]any{"text": text}}
			if !final {
				parts = []any{map[string]any{"functionCall": map[string]any{"id": "a", "name": "weather", "args": map[string]any{"city": "Москва"}}, "thoughtSignature": "signed-context"}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": parts}, "finishReason": "STOP"}}, "usageMetadata": map[string]int{"promptTokenCount": 3, "candidatesTokenCount": 2}})
		}
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	frames := []string{}
	switch provider {
	case "openai":
		frames = []string{`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"weather","arguments":""}}]}}]}`, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Москва\"}"}}]},"finish_reason":"tool_calls"}]}`, `[DONE]`}
	case "gigachat":
		frames = []string{`{"choices":[{"delta":{"function_call":{"name":"weather","arguments":{"city":"Москва"}}},"finish_reason":"function_call"}]}`, `[DONE]`}
	case "anthropic":
		frames = []string{`{"type":"message_start","message":{"usage":{"input_tokens":3}}}`, `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"a","name":"weather","input":{}}}`, `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Москва\"}"}}`, `{"type":"content_block_stop","index":2}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`, `{"type":"message_stop"}`}
	case "gemini":
		frames = []string{`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"a","name":"weather","args":{"city":"Москва"}},"thoughtSignature":"signed-context"}]},"finishReason":"STOP"}]}`}
	}
	for _, frame := range frames {
		_, _ = io.WriteString(w, "data: "+frame+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func TestUnsupportedToolsAndInvalidHistoryDoNotBill(t *testing.T) {
	called := 0
	svc, _, ledger := testService(nil)
	svc.BodyLimit = 1 << 20
	svc.Chat = func(context.Context, routing.Endpoint, adapters.ChatRequest, func(adapters.ChatDelta) error) (adapters.Reply, error) {
		called++
		return adapters.Reply{}, nil
	}
	for _, body := range []string{
		`{"model":"gpt","messages":[{"role":"user","content":"a"}],"tools":` + toolDefinition + `}`,
		`{"model":"gpt","messages":[{"role":"tool","tool_call_id":"absent","content":"a"}]}`,
		`{"model":"gpt","messages":[{"role":"user","content":"a"}],"tools":` + toolDefinition + `,"tool_choice":"bogus"}`,
	} {
		rec := call(svc, "POST", "/v1/chat/completions", "secret", "", body)
		if rec.Code != 400 {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	if called != 0 || ledger.Revenue() != 0 || !ledger.Balanced() {
		t.Fatal(called, ledger.Revenue())
	}
}
