package gatewayruntime

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ilyaero1911/api-aggregator/internal/mockprovider"
)

func TestRuntimeChatCacheReplayStreamAndUnsupportedRoutes(t *testing.T) {
	var upstreamCalls atomic.Int64
	fixture := mockprovider.Handler()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	runtime, err := New(func(key string) string {
		return map[string]string{"GATEWAY_API_KEY": "client-test-key", "GATEWAY_UPSTREAM_URL": upstream.URL + "/v1"}[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(runtime.Handler)
	defer server.Close()
	request := func(path, body, key, idem string) (int, http.Header, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Idempotency-Key", idem)
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, response.Header, string(raw)
	}
	body := `{"model":"mock/chat","cache":true,"messages":[{"role":"user","content":"synthetic runtime test"}]}`
	if code, _, _ := request("/v1/chat/completions", body, "wrong", ""); code != 401 || upstreamCalls.Load() != 0 {
		t.Fatal("auth did not stop upstream", code)
	}
	code, headers, first := request("/v1/chat/completions", body, "client-test-key", "once")
	var reply struct {
		ID      string `json:"id"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(first), &reply); err != nil {
		t.Fatal(err)
	}
	if code != 200 || len(reply.Choices) != 1 || reply.Choices[0].Message.Content != "mock response" || reply.ID != headers.Get("X-Generation-Id") {
		t.Fatal("wired chat failed", code, first)
	}
	if code, _, retry := request("/v1/chat/completions", body, "client-test-key", "once"); code != 200 || retry != first || upstreamCalls.Load() != 1 {
		t.Fatal("retry called provider", code, retry, upstreamCalls.Load())
	}
	if code, headers, raw := request("/v1/chat/completions", body, "client-test-key", ""); code != 200 || headers.Get("X-Cache") != "hit" || upstreamCalls.Load() != 1 {
		t.Fatal("cache not connected", code, raw)
	}
	stream := strings.TrimSuffix(body, "}") + `,"stream":true,"stream_options":{"include_usage":true}}`
	if code, headers, raw := request("/v1/chat/completions", stream, "client-test-key", ""); code != 200 || !strings.HasPrefix(headers.Get("Content-Type"), "text/event-stream") || !strings.Contains(raw, "mock response") || !strings.Contains(raw, "[DONE]") || upstreamCalls.Load() != 2 {
		t.Fatal("wired SSE failed", code, headers, raw)
	}
	if revenue := runtime.Service.Ledger.Revenue(); revenue != 2*runtime.Service.Hold+1 || !runtime.Service.Ledger.Balanced() {
		t.Fatal("HTTP path accounting mismatch", revenue)
	}
	for _, path := range []string{"/v1/messages", "/v1/responses", "/v1/abuse", "/v1/keys"} {
		if code, _, _ := request(path, `{}`, "client-test-key", ""); code != 501 {
			t.Fatal("unwired route must stay explicit", path, code)
		}
	}
}

func TestRuntimeRejectsInvalidConfiguration(t *testing.T) {
	for _, values := range []map[string]string{
		{}, {"GATEWAY_API_KEY": "key", "GATEWAY_UPSTREAM_URL": "file:///tmp/provider"},
		{"GATEWAY_API_KEY": "key", "GATEWAY_UPSTREAM_URL": "http://user:password@localhost/v1"},
		{"GATEWAY_API_KEY": "key", "GATEWAY_UPSTREAM_URL": "http://localhost/v1?api_key=bad"},
		{"GATEWAY_API_KEY": "key", "GATEWAY_INITIAL_BALANCE": "-1"},
		{"GATEWAY_API_KEY": "key", "GATEWAY_BODY_LIMIT": "0"},
	} {
		if _, err := New(func(key string) string { return values[key] }); err == nil {
			t.Fatal("invalid config accepted", values)
		}
	}
}
