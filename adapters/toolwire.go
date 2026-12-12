package adapters

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ilyaero1911/api-aggregator/apierr"
)

func newCallID() string {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic(err)
	}
	return "call_" + hex.EncodeToString(id[:])
}

type ToolDelta struct {
	Index        int             `json:"index"`
	ID           string          `json:"id,omitempty"`
	Type         string          `json:"type,omitempty"`
	Function     CalledFunction  `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

type ChatDelta struct {
	Content   string      `json:"content,omitempty"`
	ToolCalls []ToolDelta `json:"tool_calls,omitempty"`
}

type providerUsage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

type providerBlock struct {
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Text         string          `json:"text"`
	Input        json.RawMessage `json:"input"`
	Signature    string          `json:"thoughtSignature"`
	FunctionCall *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
}

func stopReason(reason string, tools bool) string {
	if tools {
		return "tool_calls"
	}
	switch reason {
	case "end_turn", "stop_sequence", "STOP":
		return "stop"
	case "max_tokens", "MAX_TOKENS":
		return "length"
	case "SAFETY":
		return "content_filter"
	}
	return reason
}

func DecodeChat(provider string, raw []byte) (Reply, error) {
	var reply Reply
	switch provider {
	case "openai", "deepseek", "gigachat":
		var body struct {
			Choices []struct {
				Message struct {
					Content      json.RawMessage `json:"content"`
					ToolCalls    []ToolCall      `json:"tool_calls"`
					FunctionCall *struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function_call"`
				} `json:"message"`
				Finish string `json:"finish_reason"`
			} `json:"choices"`
			Usage providerUsage `json:"usage"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return reply, err
		}
		if len(body.Choices) == 0 {
			return reply, apierr.New(apierr.ProviderError, "в ответе отсутствует choices")
		}
		choice := body.Choices[0]
		text, err := contentText(choice.Message.Content)
		if err != nil {
			return reply, apierr.New(apierr.ProviderError, "некорректное содержимое ответа")
		}
		reply.Text, reply.ToolCalls = text, choice.Message.ToolCalls
		if f := choice.Message.FunctionCall; f != nil {
			args := f.Arguments
			var encoded string
			if json.Unmarshal(args, &encoded) == nil {
				args = json.RawMessage(encoded)
			}
			call, err := makeCall("", f.Name, args, "")
			if err != nil {
				return reply, err
			}
			reply.ToolCalls = append(reply.ToolCalls, call)
		}
		reply.Finish = stopReason(choice.Finish, len(reply.ToolCalls) > 0)
		reply.Usage = Usage{Input: body.Usage.Prompt, Output: body.Usage.Completion}
	case "anthropic":
		var body struct {
			Content []providerBlock `json:"content"`
			Stop    string          `json:"stop_reason"`
			Usage   providerUsage   `json:"usage"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return reply, err
		}
		for _, block := range body.Content {
			if block.Type == "text" {
				reply.Text += block.Text
			}
			if block.Type == "tool_use" {
				call, err := makeCall(block.ID, block.Name, block.Input, "")
				if err != nil {
					return reply, err
				}
				reply.ToolCalls = append(reply.ToolCalls, call)
			}
		}
		reply.Finish = stopReason(body.Stop, len(reply.ToolCalls) > 0)
		reply.Usage = Usage{Input: body.Usage.Input, Output: body.Usage.Output, CacheRead: body.Usage.CacheRead, CacheWrite: body.Usage.CacheWrite}
	case "gemini":
		var body struct {
			Candidates []struct {
				Content struct {
					Parts []providerBlock `json:"parts"`
				} `json:"content"`
				Finish string `json:"finishReason"`
			} `json:"candidates"`
			Usage struct {
				Input    int64 `json:"promptTokenCount"`
				Output   int64 `json:"candidatesTokenCount"`
				Cached   int64 `json:"cachedContentTokenCount"`
				Thinking int64 `json:"thoughtsTokenCount"`
			} `json:"usageMetadata"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return reply, err
		}
		if len(body.Candidates) == 0 {
			return reply, apierr.New(apierr.ProviderError, "в ответе отсутствует candidates")
		}
		for _, part := range body.Candidates[0].Content.Parts {
			reply.Text += part.Text
			if f := part.FunctionCall; f != nil {
				call, err := makeCall(f.ID, f.Name, f.Args, part.Signature)
				if err != nil {
					return reply, err
				}
				reply.ToolCalls = append(reply.ToolCalls, call)
			}
		}
		reply.Finish = stopReason(body.Candidates[0].Finish, len(reply.ToolCalls) > 0)
		reply.Usage = Usage{Input: body.Usage.Input, Output: body.Usage.Output, CacheRead: body.Usage.Cached, Reasoning: body.Usage.Thinking}
	default:
		return reply, badTool("provider", "неизвестный протокол адаптера")
	}
	if reply.Finish == "" {
		return reply, apierr.New(apierr.ProviderError, "ответ провайдера не завершён")
	}
	return reply, nil
}

// ReadToolStream parses SSE, keeps tool indices stable across interleaved deltas,
// and refuses to bill a truncated stream as a successfully completed response.
func ReadToolStream(provider string, reader io.Reader, emit func(ChatDelta) error) (Reply, error) {
	var reply Reply
	blocks := map[int]int{}
	finished := false
	push := func(delta ChatDelta) error {
		reply.Text += delta.Content
		for _, part := range delta.ToolCalls {
			if part.Index < 0 || part.Index > len(reply.ToolCalls) {
				return apierr.New(apierr.ProviderError, "некорректный индекс tool call")
			}
			if part.Index == len(reply.ToolCalls) {
				reply.ToolCalls = append(reply.ToolCalls, ToolCall{Type: "function"})
			}
			call := &reply.ToolCalls[part.Index]
			if part.ID != "" {
				call.ID = part.ID
			}
			if part.Function.Name != "" {
				call.Function.Name += part.Function.Name
			}
			call.Function.Arguments += part.Function.Arguments
			if len(part.ExtraContent) > 0 {
				call.ExtraContent = part.ExtraContent
			}
		}
		if emit != nil && (delta.Content != "" || len(delta.ToolCalls) > 0) {
			return emit(delta)
		}
		return nil
	}
	process := func(data []byte) error {
		if bytes.Equal(data, []byte("[DONE]")) {
			finished = true
			return nil
		}
		var envelope struct {
			Type  string          `json:"type"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &envelope) != nil {
			return apierr.New(apierr.ProviderError, "некорректный SSE JSON")
		}
		if len(envelope.Error) > 0 || envelope.Type == "error" {
			return apierr.New(apierr.ProviderError, "ошибка в потоке провайдера")
		}
		switch provider {
		case "openai", "deepseek", "gigachat":
			var body struct {
				Choices []struct {
					Delta struct {
						Content  string      `json:"content"`
						Tools    []ToolDelta `json:"tool_calls"`
						Function *struct {
							Name      string          `json:"name"`
							Arguments json.RawMessage `json:"arguments"`
						} `json:"function_call"`
					} `json:"delta"`
					Finish string `json:"finish_reason"`
				} `json:"choices"`
				Usage providerUsage `json:"usage"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				return err
			}
			for _, choice := range body.Choices {
				delta := ChatDelta{Content: choice.Delta.Content, ToolCalls: choice.Delta.Tools}
				if f := choice.Delta.Function; f != nil {
					id := ""
					if len(reply.ToolCalls) == 0 {
						id = newCallID()
					}
					args := ""
					if len(f.Arguments) > 0 {
						if json.Unmarshal(f.Arguments, &args) != nil {
							args = string(f.Arguments)
						}
					}
					delta.ToolCalls = append(delta.ToolCalls, ToolDelta{Index: 0, ID: id, Type: "function", Function: CalledFunction{Name: f.Name, Arguments: args}})
				}
				if err := push(delta); err != nil {
					return err
				}
				if choice.Finish != "" {
					reply.Finish = stopReason(choice.Finish, len(reply.ToolCalls) > 0)
					finished = true
				}
			}
			if body.Usage.Prompt > 0 {
				reply.Usage.Input = body.Usage.Prompt
			}
			if body.Usage.Completion > 0 {
				reply.Usage.Output = body.Usage.Completion
			}
		case "anthropic":
			var event struct {
				Type    string        `json:"type"`
				Index   int           `json:"index"`
				Block   providerBlock `json:"content_block"`
				Message struct {
					Usage providerUsage `json:"usage"`
				} `json:"message"`
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
					JSON string `json:"partial_json"`
					Stop string `json:"stop_reason"`
				} `json:"delta"`
				Usage providerUsage `json:"usage"`
			}
			if err := json.Unmarshal(data, &event); err != nil {
				return err
			}
			switch event.Type {
			case "message_start":
				u := event.Message.Usage
				reply.Usage = Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
			case "content_block_start":
				if event.Block.Type == "tool_use" {
					index := len(reply.ToolCalls)
					blocks[event.Index] = index
					id := event.Block.ID
					if id == "" {
						id = newCallID()
					}
					args := ""
					if len(event.Block.Input) > 0 && string(event.Block.Input) != "{}" {
						args = string(event.Block.Input)
					}
					return push(ChatDelta{ToolCalls: []ToolDelta{{Index: index, ID: id, Type: "function", Function: CalledFunction{Name: event.Block.Name, Arguments: args}}}})
				}
				if event.Block.Type == "text" && event.Block.Text != "" {
					return push(ChatDelta{Content: event.Block.Text})
				}
			case "content_block_delta":
				if event.Delta.Type == "text_delta" {
					return push(ChatDelta{Content: event.Delta.Text})
				}
				if event.Delta.Type == "input_json_delta" {
					index, ok := blocks[event.Index]
					if !ok {
						return apierr.New(apierr.ProviderError, "дельта до начала tool_use")
					}
					return push(ChatDelta{ToolCalls: []ToolDelta{{Index: index, Function: CalledFunction{Arguments: event.Delta.JSON}}}})
				}
			case "content_block_stop":
				if index, ok := blocks[event.Index]; ok && reply.ToolCalls[index].Function.Arguments == "" {
					return push(ChatDelta{ToolCalls: []ToolDelta{{Index: index, Function: CalledFunction{Arguments: "{}"}}}})
				}
			case "message_delta":
				reply.Usage.Output = event.Usage.Output
				if event.Delta.Stop != "" {
					reply.Finish = stopReason(event.Delta.Stop, len(reply.ToolCalls) > 0)
				}
			case "message_stop":
				finished = true
			}
		case "gemini":
			// Default generateContent SSE returns complete functionCall objects;
			// streamFunctionCallArguments is deliberately not enabled.
			var event map[string]json.RawMessage
			if err := json.Unmarshal(data, &event); err != nil {
				return err
			}
			// DecodeChat requires a final reason; an intermediate frame does not.
			var frame struct {
				Candidates []struct {
					Content struct {
						Parts []providerBlock `json:"parts"`
					} `json:"content"`
					Finish string `json:"finishReason"`
				} `json:"candidates"`
			}
			if err := json.Unmarshal(data, &frame); err != nil {
				return err
			}
			if len(frame.Candidates) == 0 {
				return nil
			}
			final := frame.Candidates[0].Finish
			if final == "" {
				var candidates []map[string]any
				if err := json.Unmarshal(event["candidates"], &candidates); err != nil {
					return err
				}
				candidates[0]["finishReason"] = "STOP"
				event["candidates"], _ = json.Marshal(candidates)
				data, _ = json.Marshal(event)
			}
			part, err := DecodeChat(provider, data)
			if err != nil {
				return err
			}
			delta := ChatDelta{Content: part.Text}
			for i, call := range part.ToolCalls {
				delta.ToolCalls = append(delta.ToolCalls, ToolDelta{Index: len(reply.ToolCalls) + i, ID: call.ID, Type: "function", Function: call.Function, ExtraContent: call.ExtraContent})
			}
			if err := push(delta); err != nil {
				return err
			}
			if part.Usage.Input > 0 {
				reply.Usage.Input = part.Usage.Input
			}
			if part.Usage.Output > 0 {
				reply.Usage.Output = part.Usage.Output
			}
			if final != "" {
				reply.Finish = stopReason(final, len(reply.ToolCalls) > 0)
				finished = true
			}
		default:
			return badTool("provider", "неизвестный протокол адаптера")
		}
		return nil
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var data []byte
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		err := process(bytes.TrimSuffix(data, []byte("\n")))
		data = nil
		return err
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return reply, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")...)
			data = append(data, '\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return reply, err
	}
	if err := flush(); err != nil {
		return reply, err
	}
	if !finished {
		return reply, io.ErrUnexpectedEOF
	}
	if reply.Finish == "" {
		reply.Finish = stopReason("stop", len(reply.ToolCalls) > 0)
	}
	return reply, nil
}

// ChatHTTP is an opt-in real transport. BaseURL is trusted service configuration,
// never a value taken from a client request. Client may supply a TLS transport.
type ChatHTTP struct {
	Provider, BaseURL, APIKey string
	Client                    *http.Client
}

func (c ChatHTTP) Call(ctx context.Context, r ChatRequest, emit func(ChatDelta) error) (Reply, error) {
	raw, err := EncodeChat(c.Provider, r)
	if err != nil {
		return Reply{}, err
	}
	address := strings.TrimRight(c.BaseURL, "/")
	switch c.Provider {
	case "anthropic":
		address += "/messages"
	case "gemini":
		address += "/models/" + url.PathEscape(strings.TrimPrefix(r.Model, "models/"))
		if r.Stream {
			address += ":streamGenerateContent?alt=sse"
		} else {
			address += ":generateContent"
		}
	default:
		address += "/chat/completions"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(raw))
	if err != nil {
		return Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	switch c.Provider {
	case "anthropic":
		req.Header.Set("x-api-key", c.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	case "gemini":
		req.Header.Set("x-goog-api-key", c.APIKey)
	default:
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if r.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	// Do not forward provider credentials to a redirect destination, including
	// when an injected client normally follows redirects.
	ownedClient := *client
	ownedClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := ownedClient.Do(req)
	if err != nil {
		return Reply{}, MapTransport(c.Provider, err)
	}
	defer response.Body.Close()
	const limit = 32 << 20
	reader := io.LimitReader(response.Body, limit+1)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(reader, 4096))
		mapped := MapDeepSeek(response.StatusCode, body)
		if mapped.Metadata != nil {
			mapped.Metadata.Provider = c.Provider
		}
		return Reply{}, mapped
	}
	var reply Reply
	if r.Stream {
		reply, err = ReadToolStream(c.Provider, reader, emit)
	} else {
		body, readErr := io.ReadAll(reader)
		if readErr != nil {
			return Reply{}, readErr
		}
		if len(body) > limit {
			return Reply{}, apierr.New(apierr.ProviderError, "ответ провайдера слишком большой")
		}
		reply, err = DecodeChat(c.Provider, body)
	}
	if err != nil {
		return reply, fmt.Errorf("поток/ответ провайдера: %w", err)
	}
	if err = r.ValidateReply(reply); err != nil {
		return reply, err
	}
	return reply, nil
}
