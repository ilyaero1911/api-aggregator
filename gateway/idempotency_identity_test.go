package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/routing"
)

func TestIdempotencyRejectsDifferentPayloadAndStream(t *testing.T) {
	calls := 0
	svc, _, ledger := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
		calls++
		return adapters.Reply{Text: "first answer"}, nil
	})
	svc.Idem = NewIdem(time.Hour)
	body := `{"model":"gpt","messages":[{"role":"user","content":"first"}]}`
	request := func(payload, gen string) *httpResponse {
		req := httpReq(svc, "POST", "/v1/chat/completions", "secret", payload)
		req.Header.Set("Idempotency-Key", "once")
		req.Header.Set("X-Generation-Id", gen)
		return httpRec(svc, req)
	}
	first := request(body, "first")
	if first.Code != 200 {
		t.Fatal(first.Code, first.Body.String())
	}
	revenue := ledger.Revenue()
	for _, changed := range []string{
		strings.Replace(body, `"first"`, `"second"`, 1),
		strings.Replace(body, `"user"`, `"system"`, 1),
		strings.TrimSuffix(body, "}") + `,"stream":true}`,
		strings.TrimSuffix(body, "}") + `,"max_tokens":5}`,
	} {
		rec := request(changed, "different")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
			t.Fatal("different request replayed old result", rec.Code, rec.Body.String())
		}
	}
	retry := request(` {"messages":[{"content":"first","role":"user"}],"model":"gpt"} `, "retry")
	if retry.Code != 200 || retry.Body.String() != first.Body.String() || retry.Header.Get("X-Generation-Id") != "first" {
		t.Fatal("valid retry no longer replays", retry.Code, retry.Body.String())
	}
	if calls != 1 || ledger.Revenue() != revenue {
		t.Fatal("replay or conflict invoked upstream or charged again", calls, ledger.Revenue())
	}
	if _, ok := ledger.Captured("different"); ok {
		t.Fatal("conflicting request was captured")
	}
}

func TestIdempotencyTenantAndKeyBoundaries(t *testing.T) {
	idem := NewIdem(time.Hour)
	now := time.Now()
	idem.BeginRequest("org\nchild", "key", "request", false, now)
	idem.Finish("org\nchild", "key", "gen", []byte("private"), now)
	if _, _, replay, conflict := idem.BeginRequest("org", "child\nkey", "request", false, now); replay || conflict {
		t.Fatal("different account and key shared slot")
	}
	if _, _, replay, conflict := idem.BeginRequest("org\nchild", "key", "changed", false, now); replay || !conflict {
		t.Fatal("different payload shared slot")
	}
	if _, _, replay, conflict := idem.BeginRequest("org\nchild", "key", "changed", false, now.Add(2*time.Hour)); replay || conflict {
		t.Fatal("expired key could not be reused")
	}
}

func TestChatRejectsTrailingJSONBeforeBilling(t *testing.T) {
	svc, _, ledger := testService(nil)
	revenue, balance := ledger.Revenue(), ledger.Wallet("acc")
	for _, suffix := range []string{` {}`, ` garbage`} {
		rec := call(svc, "POST", "/v1/chat/completions", "secret", "invalid", `{"model":"gpt","messages":[{"role":"user","content":"hello"}]}`+suffix)
		if rec.Code != 400 || ledger.Revenue() != revenue || ledger.Wallet("acc") != balance {
			t.Fatal("trailing JSON accepted or billed", rec.Code, rec.Body.String())
		}
	}
}
