package gateway

import (
	"context"
	"encoding/json"
	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/routing"
	"strings"
	"testing"
)

func TestStreamBypassesOrdinaryResponseCache(t *testing.T) {
	svc, _, _ := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
		return adapters.Reply{Text: "cached"}, nil
	})
	svc.Cache = NewResponseCache()
	streamed := 0
	svc.StreamMock = func(_ context.Context, _ string, emit func(string) error) (adapters.Reply, error) {
		streamed++
		return adapters.Reply{}, emit("stream")
	}
	ordinary := `{"model":"gpt","cache":true,"messages":[{"role":"user","content":"hello"}]}`
	if rec := call(svc, "POST", "/v1/chat/completions", "secret", "plain", ordinary); rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	for _, id := range []string{"stream1", "stream2"} {
		rec := call(svc, "POST", "/v1/chat/completions", "secret", id, strings.TrimSuffix(ordinary, "}")+`,"stream":true}`)
		if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	if streamed != 2 {
		t.Fatal("cache intercepted stream", streamed)
	}
	// The ordinary cache must still be usable after streaming.
	if rec := call(svc, "POST", "/v1/chat/completions", "secret", "plain-after-stream", ordinary); rec.Code != 200 || rec.Header().Get("X-Cache") != "hit" {
		t.Fatal("ordinary cache lost", rec.Code, rec.Body.String())
	}
}

func TestStreamChunksAreJSONWithControlCharacters(t *testing.T) {
	svc, _, _ := testService(nil)
	want := "zero\x00 bell\a vertical\v newline\n emoji 🧪"
	svc.StreamMock = func(_ context.Context, _ string, emit func(string) error) (adapters.Reply, error) {
		return adapters.Reply{}, emit(want)
	}
	rec := call(svc, "POST", "/v1/chat/completions", "secret", "controls", `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	got := ""
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err != nil {
			t.Fatalf("invalid SSE JSON: %s: %v", line, err)
		}
		for _, choice := range chunk.Choices {
			got += choice.Delta.Content
		}
	}
	if got != want {
		t.Fatalf("content changed: %q", got)
	}
}
