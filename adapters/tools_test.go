package adapters

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func toolRequest() ChatRequest {
	return ChatRequest{Model: "model", Messages: []Message{{Role: "user", Content: json.RawMessage(`"Погода?"`)}}, Tools: []Tool{{Type: "function", Function: Function{Name: "weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`)}}}}
}

func TestToolChoiceProtocols(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "gemini", "gigachat"} {
		for _, mode := range []string{"auto", "none", "required", "function"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				r := toolRequest()
				r.ToolChoice, _ = json.Marshal(mode)
				if mode == "function" {
					r.ToolChoice = json.RawMessage(`{"type":"function","function":{"name":"weather"}}`)
				}
				raw, err := EncodeChat(provider, r)
				if err != nil {
					t.Fatal(err)
				}
				var got map[string]any
				if err = json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				switch provider {
				case "openai":
					if mode == "function" {
						if got["tool_choice"].(map[string]any)["function"].(map[string]any)["name"] != "weather" {
							t.Fatal(got)
						}
					} else if got["tool_choice"] != mode {
						t.Fatal(got)
					}
				case "anthropic":
					want := map[string]string{"auto": "auto", "none": "none", "required": "any", "function": "tool"}[mode]
					if got["tool_choice"].(map[string]any)["type"] != want {
						t.Fatal(got)
					}
				case "gemini":
					want := map[string]string{"auto": "AUTO", "none": "NONE", "required": "ANY", "function": "ANY"}[mode]
					if got["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)["mode"] != want {
						t.Fatal(got)
					}
				case "gigachat":
					if mode == "required" || mode == "function" {
						if got["function_call"].(map[string]any)["name"] != "weather" {
							t.Fatal(got)
						}
					} else if got["function_call"] != mode {
						t.Fatal(got)
					}
				}
			})
		}
	}
}

func TestToolValidation(t *testing.T) {
	cases := map[string]func(*ChatRequest){
		"unknown choice": func(r *ChatRequest) { r.ToolChoice = json.RawMessage(`"sometimes"`) },
		"unknown named function": func(r *ChatRequest) {
			r.ToolChoice = json.RawMessage(`{"type":"function","function":{"name":"missing"}}`)
		},
		"duplicate tool": func(r *ChatRequest) { r.Tools = append(r.Tools, r.Tools[0]) },
		"invalid schema": func(r *ChatRequest) { r.Tools[0].Function.Parameters = json.RawMessage(`[]`) },
		"orphan result": func(r *ChatRequest) {
			r.Messages = append(r.Messages, Message{Role: "tool", ToolCallID: "missing", Content: json.RawMessage(`"result"`)})
		},
		"missing result": func(r *ChatRequest) {
			r.Messages = append(r.Messages, Message{Role: "assistant", Content: json.RawMessage(`null`), ToolCalls: []ToolCall{{ID: "call1", Type: "function", Function: CalledFunction{Name: "weather", Arguments: `{}`}}}})
		},
		"invalid argument JSON": func(r *ChatRequest) {
			r.Messages = append(r.Messages, Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "call1", Type: "function", Function: CalledFunction{Name: "weather", Arguments: `{`}}}})
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := toolRequest()
			change(&r)
			if r.Validate() == nil {
				t.Fatal("некорректный запрос принят")
			}
		})
	}
	falseValue := false
	r := toolRequest()
	r.ParallelToolCalls = &falseValue
	if _, err := EncodeChat("gemini", r); err == nil {
		t.Fatal("невыполнимая гарантия parallel=false потерялась")
	}
	raw, err := EncodeChat("anthropic", r)
	if err != nil || !strings.Contains(string(raw), `"disable_parallel_tool_use":true`) {
		t.Fatal(string(raw), err)
	}
	r = toolRequest()
	r.Tools = append(r.Tools, Tool{Type: "function", Function: Function{Name: "clock", Parameters: json.RawMessage(`{"type":"object"}`)}})
	r.ToolChoice = json.RawMessage(`"required"`)
	if _, err = EncodeChat("gigachat", r); err == nil {
		t.Fatal("required для нескольких функций GigaChat должен отклоняться")
	}
}

func TestToolStreamIndicesAndTruncation(t *testing.T) {
	openai := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"weather","arguments":""}},{"index":1,"id":"b","type":"function","function":{"name":"clock","arguments":""}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"city\":"}},{"index":0,"function":{"arguments":"{\"city\":\"Москва\"}"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"Москва\"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	var deltas []ChatDelta
	reply, err := ReadToolStream("openai", strings.NewReader(openai), func(d ChatDelta) error { deltas = append(deltas, d); return nil })
	if err != nil || len(reply.ToolCalls) != 2 || reply.ToolCalls[0].ID != "a" || reply.ToolCalls[1].ID != "b" || reply.ToolCalls[1].Function.Arguments != `{"city":"Москва"}` {
		t.Fatal(reply, err)
	}
	if len(deltas) != 3 || deltas[1].ToolCalls[0].Index != 1 {
		t.Fatal(deltas)
	}
	truncated := strings.Split(openai, "\n\ndata:")[0] + "\n\n"
	if _, err = ReadToolStream("openai", strings.NewReader(truncated), nil); err != io.ErrUnexpectedEOF {
		t.Fatal("обрыв потока не обнаружен", err)
	}

	broken := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":9,\"function\":{\"arguments\":\"{}\"}}]}}]}\n\n"
	if _, err = ReadToolStream("openai", strings.NewReader(broken), nil); err == nil {
		t.Fatal("индекс вне диапазона принят")
	}
}

func TestAnthropicStreamBlockIndices(t *testing.T) {
	stream := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":7}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Проверю"}}

data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"weather","input":{}}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Москва\"}"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}

data: {"type":"message_stop"}

`
	var index int
	reply, err := ReadToolStream("anthropic", strings.NewReader(stream), func(d ChatDelta) error {
		if len(d.ToolCalls) > 0 {
			index = d.ToolCalls[0].Index
		}
		return nil
	})
	if err != nil || index != 0 || len(reply.ToolCalls) != 1 || reply.ToolCalls[0].Function.Arguments != `{"city":"Москва"}` || reply.Usage.Input != 7 || reply.Usage.Output != 4 || reply.Finish != "tool_calls" {
		t.Fatal(reply, index, err)
	}
}

func TestGeminiSignatureRoundTrip(t *testing.T) {
	raw := `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"a","name":"weather","args":{"city":"Москва"}},"thoughtSignature":"signed-context"}]},"finishReason":"STOP"}]}`
	reply, err := DecodeChat("gemini", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	r := toolRequest()
	r.Messages = append(r.Messages, Message{Role: "assistant", ToolCalls: reply.ToolCalls}, Message{Role: "tool", ToolCallID: "a", Content: json.RawMessage(`"20 C"`)})
	encoded, err := EncodeChat("gemini", r)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Contents []struct {
			Parts []struct {
				Signature string `json:"thoughtSignature"`
				Result    struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"functionResponse"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err = json.Unmarshal(encoded, &body); err != nil {
		t.Fatal(err)
	}
	if body.Contents[1].Parts[0].Signature != "signed-context" || body.Contents[2].Parts[0].Result.ID != "a" || body.Contents[2].Parts[0].Result.Name != "weather" {
		t.Fatal(string(encoded))
	}
}
