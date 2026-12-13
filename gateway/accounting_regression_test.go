package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/billing"
	"github.com/ilyaero1911/api-aggregator/routing"
)

const cachedChat = `{"model":"gpt","cache":true,"messages":[{"role":"user","content":"cache accounting"}]}`

func cachedService(t *testing.T) (*Service, *billing.Ledger, *int) {
	t.Helper()
	calls := new(int)
	svc, _, ledger := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
		(*calls)++
		return adapters.Reply{Text: "cached answer", Usage: adapters.Usage{Output: 3}}, nil
	})
	svc.Cache = NewResponseCache()
	svc.Gens = NewGenerations()
	svc.Idem = NewIdem(time.Hour)
	if rec := call(svc, http.MethodPost, "/v1/chat/completions", "secret", "warm", cachedChat); rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	return svc, ledger, calls
}

func TestCacheHitRejectsInsufficientBalance(t *testing.T) {
	svc, ledger, calls := cachedService(t)
	if _, err := ledger.Adjust("empty", "acc", -ledger.Wallet("acc"), "test withdrawal", "test"); err != nil {
		t.Fatal(err)
	}
	revenue := ledger.Revenue()
	request := func() *http.Request {
		req := httpReq(svc, http.MethodPost, "/v1/chat/completions", "secret", cachedChat)
		req.Header.Set("X-Generation-Id", "unfunded")
		req.Header.Set("Idempotency-Key", "fund-later")
		return req
	}
	rec := httpRec(svc, request())
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("unfunded cache hit returned %d: %s", rec.Code, rec.Body.String())
	}
	if _, captured := ledger.Captured("unfunded"); captured || ledger.Revenue() != revenue || *calls != 1 {
		t.Fatal("rejected hit changed accounting or called provider")
	}
	if err := ledger.Deposit("acc", 1); err != nil {
		t.Fatal(err)
	}
	retry := httpRec(svc, request())
	if retry.Code != http.StatusOK || ledger.Revenue() != revenue+1 || ledger.Wallet("acc") != 0 || *calls != 1 {
		t.Fatal("failed cache authorization blocked retry after funding", retry.Code, retry.Body.String())
	}
}

func TestCacheHitIdentityAndIdempotentCharge(t *testing.T) {
	svc, ledger, calls := cachedService(t)
	revenue, balance := ledger.Revenue(), ledger.Wallet("acc")
	request := func(gen string) *http.Request {
		req := httpReq(svc, http.MethodPost, "/v1/chat/completions", "secret", cachedChat)
		req.Header.Set("X-Generation-Id", gen)
		req.Header.Set("Idempotency-Key", "cached-retry")
		return req
	}
	first := httpRec(svc, request("hit"))
	var body chatResponse
	if err := json.Unmarshal(first.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if first.Code != 200 || first.Header.Get("X-Cache") != "hit" || first.Header.Get("X-Generation-Id") != "hit" || body.ID != "hit" {
		t.Fatal("cache hit retained original generation", first.Header, first.Body.String())
	}
	if gen, ok := svc.Gens.Get("acc", "hit"); !ok || !gen.CacheHit || gen.Tokens != 3 {
		t.Fatal("missing cache generation trace", gen, ok)
	}
	second := httpRec(svc, request("retry"))
	if second.Code != 200 || second.Body.String() != first.Body.String() || second.Header.Get("X-Generation-Id") != "hit" {
		t.Fatal("idempotent cache replay changed response", second.Header, second.Body.String())
	}
	if ledger.Revenue() != revenue+1 || ledger.Wallet("acc") != balance-1 || *calls != 1 || !ledger.Balanced() {
		t.Fatal("cache retry was billed twice or called upstream", ledger.Revenue()-revenue, balance-ledger.Wallet("acc"), *calls)
	}
}

func TestStreamReleasesOnlyItsOwnFairSlot(t *testing.T) {
	svc, _, _ := testService(nil)
	svc.Fair = NewFair(2, 2)
	if _, ok := svc.Fair.Acquire("acc", 0); !ok {
		t.Fatal("cannot reserve other request's slot")
	}
	svc.StreamMock = func(_ context.Context, _ string, emit func(string) error) (adapters.Reply, error) {
		return adapters.Reply{}, emit("ok")
	}
	rec := call(svc, http.MethodPost, "/v1/chat/completions", "secret", "stream-slot", `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if svc.Fair.used != 1 || svc.Fair.held["acc"] != 1 {
		t.Fatal("SSE released another request's slot", svc.Fair.used, svc.Fair.held)
	}
}
