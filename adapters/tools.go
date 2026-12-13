package adapters

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/ilyaero1911/api-aggregator/apierr"
)

// Message and ToolCall use the Chat Completions wire format. The gateway never
// executes a function: its caller supplies the corresponding role=tool message.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

type Function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict,omitempty"`
}

type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type ToolCall struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Function     CalledFunction  `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

type CalledFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ChatRequest struct {
	Model             string          `json:"model"`
	Messages          []Message       `json:"messages"`
	Tools             []Tool          `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	Temperature       *float64        `json:"temperature,omitempty"`
	MaxTokens         int             `json:"max_tokens,omitempty"`
	Stream            bool            `json:"stream,omitempty"`
}

func badTool(param, message string) error {
	return apierr.New(apierr.InvalidRequest, message).WithParam(param)
}

var functionName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func objectJSON(raw []byte) bool {
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) == nil && obj != nil
}

func (r ChatRequest) Choice() (mode, name string, err error) {
	if len(r.ToolChoice) == 0 {
		return "auto", "", nil
	}
	if json.Unmarshal(r.ToolChoice, &mode) == nil {
		if mode == "auto" || mode == "none" || mode == "required" {
			return mode, "", nil
		}
	} else {
		var choice struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(r.ToolChoice, &choice) == nil && choice.Type == "function" && functionName.MatchString(choice.Function.Name) {
			return "function", choice.Function.Name, nil
		}
	}
	return "", "", badTool("tool_choice", "ожидается auto, none, required или конкретная функция")
}

func (r ChatRequest) NeedsTools() bool {
	if len(r.Tools) > 0 {
		return true
	}
	for _, m := range r.Messages {
		if m.Role == "tool" || len(m.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// Validate rejects ambiguous histories before a provider is called or a hold is
// created. Parallel results may arrive in any order, but every call needs a result.
func (r ChatRequest) Validate() error {
	names := map[string]bool{}
	for _, tool := range r.Tools {
		f := tool.Function
		if tool.Type != "function" || !functionName.MatchString(f.Name) || names[f.Name] || !objectJSON(f.Parameters) {
			return badTool("tools", "некорректное или повторное определение функции")
		}
		names[f.Name] = true
	}
	mode, name, err := r.Choice()
	if err != nil {
		return err
	}
	if (mode == "required" && len(names) == 0) || (mode == "function" && !names[name]) {
		return badTool("tool_choice", "выбранная функция должна присутствовать в tools")
	}
	seen, pending := map[string]bool{}, map[string]bool{}
	for _, m := range r.Messages {
		if m.Role == "tool" {
			if !pending[m.ToolCallID] || len(m.ToolCalls) != 0 || len(m.Content) == 0 || string(m.Content) == "null" {
				return badTool("messages", "результат инструмента должен ссылаться на ожидающий tool_call_id")
			}
			delete(pending, m.ToolCallID)
			continue
		}
		if len(pending) > 0 {
			return badTool("messages", "сначала передайте результаты всех вызовов инструментов")
		}
		if m.Role != "user" && m.Role != "assistant" && m.Role != "system" && m.Role != "developer" {
			return badTool("messages", "неподдерживаемая роль сообщения")
		}
		if m.ToolCallID != "" || (len(m.ToolCalls) > 0 && m.Role != "assistant") {
			return badTool("messages", "tool_calls разрешены только для assistant")
		}
		for _, call := range m.ToolCalls {
			if call.ID == "" || seen[call.ID] || call.Type != "function" || !functionName.MatchString(call.Function.Name) || !objectJSON([]byte(call.Function.Arguments)) {
				return badTool("messages", "некорректный или повторный tool_call")
			}
			seen[call.ID], pending[call.ID] = true, true
		}
	}
	if len(pending) > 0 {
		return badTool("messages", "не переданы результаты вызовов инструментов")
	}
	return nil
}

// EncodeChat translates tool definitions, choices and complete conversation
// history. Unsupported semantics are rejected instead of silently discarded.
func EncodeChat(provider string, r ChatRequest) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if provider == "openai" || provider == "deepseek" {
		return json.Marshal(r)
	}
	mode, name, _ := r.Choice()
	parallel := r.ParallelToolCalls == nil || *r.ParallelToolCalls
	body := map[string]any{"model": r.Model, "stream": r.Stream}
	if r.Temperature != nil {
		body["temperature"] = *r.Temperature
	}
	if r.MaxTokens > 0 {
		body["max_tokens"] = r.MaxTokens
	}
	switch provider {
	case "anthropic":
		if r.MaxTokens <= 0 {
			body["max_tokens"] = 1024
		}
		messages, system, err := anthropicMessages(r.Messages)
		if err != nil {
			return nil, err
		}
		body["messages"] = messages
		if len(system) > 0 {
			body["system"] = system
		}
		if len(r.Tools) > 0 {
			tools := []any{}
			for _, t := range r.Tools {
				if t.Function.Strict != nil && *t.Function.Strict {
					return nil, badTool("tools", "strict не поддерживается этим адаптером Anthropic")
				}
				tools = append(tools, map[string]any{"name": t.Function.Name, "description": t.Function.Description, "input_schema": t.Function.Parameters})
			}
			body["tools"] = tools
			choice := map[string]any{"type": map[string]string{"auto": "auto", "none": "none", "required": "any", "function": "tool"}[mode]}
			if name != "" {
				choice["name"] = name
			}
			if !parallel {
				choice["disable_parallel_tool_use"] = true
			}
			body["tool_choice"] = choice
		}
	case "gemini":
		delete(body, "model")
		delete(body, "stream")
		delete(body, "temperature")
		delete(body, "max_tokens")
		contents, system, err := geminiMessages(r.Messages)
		if err != nil {
			return nil, err
		}
		body["contents"] = contents
		if len(system) > 0 {
			body["systemInstruction"] = map[string]any{"parts": system}
		}
		generation := map[string]any{}
		if r.Temperature != nil {
			generation["temperature"] = *r.Temperature
		}
		if r.MaxTokens > 0 {
			generation["maxOutputTokens"] = r.MaxTokens
		}
		if len(generation) > 0 {
			body["generationConfig"] = generation
		}
		if len(r.Tools) > 0 {
			if r.ParallelToolCalls != nil && !parallel {
				return nil, badTool("parallel_tool_calls", "Gemini не гарантирует отключение параллельных вызовов")
			}
			functions := []any{}
			for _, t := range r.Tools {
				if t.Function.Strict != nil && *t.Function.Strict {
					return nil, badTool("tools", "strict не поддерживается этим адаптером Gemini")
				}
				functions = append(functions, map[string]any{"name": t.Function.Name, "description": t.Function.Description, "parametersJsonSchema": t.Function.Parameters})
			}
			body["tools"] = []any{map[string]any{"functionDeclarations": functions}}
			choice := map[string]any{"mode": map[string]string{"auto": "AUTO", "none": "NONE", "required": "ANY", "function": "ANY"}[mode]}
			if name != "" {
				choice["allowedFunctionNames"] = []string{name}
			}
			body["toolConfig"] = map[string]any{"functionCallingConfig": choice}
		}
	case "gigachat":
		messages, err := gigaMessages(r.Messages)
		if err != nil {
			return nil, err
		}
		body["messages"] = messages
		if len(r.Tools) > 0 {
			functions := []Function{}
			for _, t := range r.Tools {
				if t.Function.Strict != nil && *t.Function.Strict {
					return nil, badTool("tools", "strict не поддерживается GigaChat")
				}
				function := t.Function
				function.Strict = nil
				functions = append(functions, function)
			}
			body["functions"] = functions
			switch mode {
			case "function":
				body["function_call"] = map[string]string{"name": name}
			case "required":
				if len(functions) != 1 {
					return nil, badTool("tool_choice", "GigaChat требует выбор одной конкретной функции")
				}
				body["function_call"] = map[string]string{"name": functions[0].Name}
			default:
				body["function_call"] = mode
			}
		}
	default:
		return nil, badTool("provider", "неизвестный протокол адаптера")
	}
	return json.Marshal(body)
}

func contentText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil || parts == nil {
		return "", badTool("messages", "ожидается текстовое содержимое")
	}
	var b strings.Builder
	for _, part := range parts {
		if part.Type != "text" {
			return "", badTool("messages", "этот адаптер tool calling принимает только текстовые блоки")
		}
		b.WriteString(part.Text)
	}
	return b.String(), nil
}

func appendMessage(messages []map[string]any, role string, parts []any, contentKey string) []map[string]any {
	if len(messages) > 0 && messages[len(messages)-1]["role"] == role {
		last := messages[len(messages)-1]
		last[contentKey] = append(last[contentKey].([]any), parts...)
		return messages
	}
	return append(messages, map[string]any{"role": role, contentKey: parts})
}

func anthropicMessages(history []Message) ([]map[string]any, []any, error) {
	var messages []map[string]any
	var system []any
	for _, m := range history {
		text, err := contentText(m.Content)
		if err != nil {
			return nil, nil, err
		}
		if m.Role == "system" || m.Role == "developer" {
			system = append(system, map[string]any{"type": "text", "text": text})
			continue
		}
		role := m.Role
		parts := []any{}
		if role == "tool" {
			role = "user"
			parts = append(parts, map[string]any{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": text})
		} else {
			if text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": text})
			}
			for _, call := range m.ToolCalls {
				parts = append(parts, map[string]any{"type": "tool_use", "id": call.ID, "name": call.Function.Name, "input": json.RawMessage(call.Function.Arguments)})
			}
			if len(parts) == 0 {
				parts = append(parts, map[string]any{"type": "text", "text": ""})
			}
		}
		messages = appendMessage(messages, role, parts, "content")
	}
	return messages, system, nil
}

func geminiMessages(history []Message) ([]map[string]any, []any, error) {
	var messages []map[string]any
	var system []any
	names := map[string]string{}
	for _, m := range history {
		text, err := contentText(m.Content)
		if err != nil {
			return nil, nil, err
		}
		if m.Role == "system" || m.Role == "developer" {
			system = append(system, map[string]any{"text": text})
			continue
		}
		role := m.Role
		if role == "assistant" {
			role = "model"
		}
		parts := []any{}
		if role == "tool" {
			role = "user"
			var result any
			if !objectJSON([]byte(text)) {
				result = map[string]any{"result": text}
			} else {
				result = json.RawMessage(text)
			}
			parts = append(parts, map[string]any{"functionResponse": map[string]any{"id": m.ToolCallID, "name": names[m.ToolCallID], "response": result}})
		} else {
			if text != "" {
				parts = append(parts, map[string]any{"text": text})
			}
			for _, call := range m.ToolCalls {
				names[call.ID] = call.Function.Name
				part := map[string]any{"functionCall": map[string]any{"id": call.ID, "name": call.Function.Name, "args": json.RawMessage(call.Function.Arguments)}}
				var extra struct {
					Google struct {
						Signature string `json:"thought_signature"`
					} `json:"google"`
				}
				if len(call.ExtraContent) > 0 && json.Unmarshal(call.ExtraContent, &extra) != nil {
					return nil, nil, badTool("messages", "неверные метаданные tool call")
				}
				if extra.Google.Signature != "" {
					part["thoughtSignature"] = extra.Google.Signature
				}
				parts = append(parts, part)
			}
		}
		messages = appendMessage(messages, role, parts, "parts")
	}
	return messages, system, nil
}

func gigaMessages(history []Message) ([]map[string]any, error) {
	var messages []map[string]any
	names := map[string]string{}
	for _, m := range history {
		text, err := contentText(m.Content)
		if err != nil {
			return nil, err
		}
		role := m.Role
		if role == "developer" {
			role = "system"
		}
		row := map[string]any{"role": role, "content": text}
		if role == "tool" {
			row["role"] = "function"
			row["name"] = names[m.ToolCallID]
		}
		if len(m.ToolCalls) > 1 {
			return nil, badTool("messages", "GigaChat не поддерживает несколько вызовов в одном сообщении")
		}
		for _, call := range m.ToolCalls {
			names[call.ID] = call.Function.Name
			row["function_call"] = map[string]any{"name": call.Function.Name, "arguments": json.RawMessage(call.Function.Arguments)}
		}
		messages = append(messages, row)
	}
	return messages, nil
}

func makeCall(id, name string, args json.RawMessage, signature string) (ToolCall, error) {
	if !functionName.MatchString(name) || !objectJSON(args) {
		return ToolCall{}, apierr.New(apierr.ProviderError, "провайдер вернул некорректный вызов функции")
	}
	if id == "" {
		id = newCallID()
	}
	call := ToolCall{ID: id, Type: "function", Function: CalledFunction{Name: name, Arguments: string(args)}}
	if signature != "" {
		call.ExtraContent, _ = json.Marshal(map[string]any{"google": map[string]string{"thought_signature": signature}})
	}
	return call, nil
}

// ValidateReply protects agent clients from malformed/unknown function calls.
func (r ChatRequest) ValidateReply(reply Reply) error {
	mode, name, err := r.Choice()
	if err != nil {
		return err
	}
	if mode == "none" && len(reply.ToolCalls) > 0 {
		return apierr.New(apierr.ProviderError, "провайдер проигнорировал tool_choice=none")
	}
	if (mode == "required" || mode == "function") && len(reply.ToolCalls) == 0 {
		return apierr.New(apierr.ProviderError, "провайдер не выполнил обязательный вызов функции")
	}
	if r.ParallelToolCalls != nil && !*r.ParallelToolCalls && len(reply.ToolCalls) > 1 {
		return apierr.New(apierr.ProviderError, "провайдер нарушил parallel_tool_calls=false")
	}
	allowed := map[string]bool{}
	for _, tool := range r.Tools {
		allowed[tool.Function.Name] = true
	}
	seen := map[string]bool{}
	for _, call := range reply.ToolCalls {
		if call.ID == "" || seen[call.ID] || call.Type != "function" || !allowed[call.Function.Name] || (name != "" && call.Function.Name != name) || !objectJSON([]byte(call.Function.Arguments)) {
			return apierr.New(apierr.ProviderError, "некорректный вызов функции в ответе провайдера")
		}
		seen[call.ID] = true
	}
	return nil
}
