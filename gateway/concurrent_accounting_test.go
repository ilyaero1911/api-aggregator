package gateway

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/routing"
)

func TestConcurrentChatAccounting(t *testing.T) {
	svc, _, ledger := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
		return adapters.Reply{Text: "ok"}, nil
	})
	const requests = 16
	balance := ledger.Wallet("acc")
	start := make(chan struct{})
	results := make(chan int, requests)
	var workers sync.WaitGroup
	for i := 0; i < requests; i++ {
		workers.Add(1)
		go func(id int) {
			defer workers.Done()
			<-start
			results <- call(svc, "POST", "/v1/chat/completions", "secret", fmt.Sprintf("concurrent-%d", id), `{"model":"gpt","messages":[{"role":"user","content":"hello"}]}`).Code
		}(i)
	}
	close(start)
	workers.Wait()
	close(results)
	for status := range results {
		if status != 200 {
			t.Errorf("parallel request returned %d", status)
		}
	}
	if ledger.Revenue() != requests*svc.Hold || ledger.Wallet("acc") != balance-requests*svc.Hold || !ledger.Balanced() {
		t.Fatal("parallel requests corrupted accounting", ledger.Revenue(), ledger.Wallet("acc"))
	}
	for i := 0; i < requests; i++ {
		if amount, ok := ledger.Captured(fmt.Sprintf("concurrent-%d", i)); !ok || amount != svc.Hold {
			t.Fatal("missing or incorrect capture", i, amount, ok)
		}
	}
}

func TestChatRejectsGenerationOwnedByAnotherAccount(t *testing.T) {
	calls := 0
	svc, keys, ledger := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
		calls++
		return adapters.Reply{Text: "private answer"}, nil
	})
	keys.Put("other", Key{Account: "other", Active: true, OrgActive: true})
	if err := ledger.Deposit("other", svc.Hold); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"gpt","messages":[{"role":"user","content":"hello"}]}`
	if rec := call(svc, "POST", "/v1/chat/completions", "secret", "owned", body); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rec := call(svc, "POST", "/v1/chat/completions", "other", "owned", body)
	if rec.Code != 400 || calls != 1 || ledger.Wallet("other") != svc.Hold || ledger.Revenue() != svc.Hold {
		t.Fatal("foreign generation replayed or billed", rec.Code, rec.Body.String(), calls)
	}
}
