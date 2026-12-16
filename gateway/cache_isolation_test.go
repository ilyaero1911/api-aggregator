package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/routing"
)

func TestResponseCacheSeparatesDifferentRequests(t *testing.T) {
	base := `{"model":"gpt","cache":true,"messages":[{"role":"user","content":"hello"}]}`
	for name, changed := range map[string]string{
		"role":        strings.Replace(base, `"user"`, `"system"`, 1),
		"temperature": strings.TrimSuffix(base, "}") + `,"temperature":0.7}`,
		"tools":       strings.TrimSuffix(base, "}") + `,"tools":[{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}]}`,
		"max_tokens":  strings.TrimSuffix(base, "}") + `,"max_tokens":17}`,
		"provider":    strings.TrimSuffix(base, "}") + `,"provider":{"only":["backup"]}}`,
		"variant":     strings.Replace(base, `"gpt"`, `"gpt:floor"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			svc, _, _ := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
				calls++
				return adapters.Reply{Text: fmt.Sprint(calls)}, nil
			})
			svc.Cache = NewResponseCache()
			svc.Chat = func(ctx context.Context, endpoint routing.Endpoint, request adapters.ChatRequest, _ func(adapters.ChatDelta) error) (adapters.Reply, error) {
				return svc.Mock(ctx, endpoint, request.Model)
			}
			// The fixture endpoints support tools so filtering does not obscure cache isolation.
			svc.Routes = routing.NewRegistry(routing.Endpoint{ID: "ep", Model: "gpt", Provider: "backup", Status: "up", Tools: true, Weight: 1})
			svc.Router = routing.NewRouter(svc.Routes, nil)
			for i, body := range []string{base, changed, changed} {
				rec := call(svc, http.MethodPost, "/v1/chat/completions", "secret", fmt.Sprintf("gen-%d", i), body)
				if rec.Code != 200 {
					t.Fatal(rec.Code, rec.Body.String())
				}
				if hit := rec.Header().Get("X-Cache") == "hit"; hit != (i == 2 && name != "tools") {
					t.Fatalf("request %d cache hit=%v: %s", i, hit, rec.Body.String())
				}
			}
			wantCalls := 2
			if name == "tools" {
				wantCalls = 3 // tool conversations intentionally bypass the response cache
			}
			if calls != wantCalls {
				t.Fatal("different request reused cached answer", calls)
			}
		})
	}
}

func TestResponseCacheCanonicalJSONAndTenantIsolation(t *testing.T) {
	calls := 0
	svc, keys, ledger := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
		calls++
		return adapters.Reply{Text: "answer"}, nil
	})
	svc.Cache = NewResponseCache()
	keys.Put("other", Key{Account: "other", Active: true, OrgActive: true})
	if err := ledger.Deposit("other", svc.Hold); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"gpt","cache":true,"messages":[{"role":"user","content":"hello"}],"seed":9007199254740993}`
	reordered := ` { "seed":9007199254740993, "messages":[{"content":"hello", "role":"user"}], "cache":true, "model":"gpt" } `
	for i, tc := range []struct {
		key, body string
		hit       bool
	}{
		{"secret", body, false}, {"secret", reordered, true},
		{"secret", strings.Replace(body, "9007199254740993", "9007199254740992", 1), false},
		{"other", body, false},
	} {
		rec := call(svc, "POST", "/v1/chat/completions", tc.key, fmt.Sprint(i), tc.body)
		if rec.Code != 200 || (rec.Header().Get("X-Cache") == "hit") != tc.hit {
			t.Fatal(i, rec.Code, rec.Header(), rec.Body.String())
		}
	}
	if calls != 3 {
		t.Fatal("canonicalization rounded a large integer or crossed tenant boundary", calls)
	}
}

func TestCacheKeyIncludesTemperatureAndUnambiguousFields(t *testing.T) {
	if CacheKey("a", "m", 0, "x") == CacheKey("a", "m", 1, "x") {
		t.Fatal("temperature ignored")
	}
	if CacheKey("a", "m\nx", 0, "y") == CacheKey("a", "m", 0, "x\ny") {
		t.Fatal("field separators collide")
	}
}
