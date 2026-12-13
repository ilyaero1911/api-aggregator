package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/routing"
)

func TestProviderPanicReleasesReservationAndIdempotency(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "chat", true: "stream"}[stream], func(t *testing.T) {
			svc, _, ledger := testService(func(context.Context, routing.Endpoint, string) (adapters.Reply, error) {
				panic("provider panic")
			})
			svc.StreamMock = func(context.Context, string, func(string) error) (adapters.Reply, error) {
				panic("stream provider panic")
			}
			svc.Idem = NewIdem(time.Hour)
			svc.Fair = NewFair(1, 1)
			body := `{"model":"gpt","messages":[{"role":"user","content":"hello"}]}`
			if stream {
				body = strings.TrimSuffix(body, "}") + `,"stream":true}`
			}
			balance := ledger.Wallet("acc")
			req := httpReq(svc, "POST", "/v1/chat/completions", "secret", body)
			req.Header.Set("X-Generation-Id", "panic")
			req.Header.Set("Idempotency-Key", "panic")
			rec := httpRec(svc, req)
			if rec.Code != 502 || ledger.Wallet("acc") != balance || ledger.Revenue() != 0 || !ledger.Balanced() {
				t.Fatal("panic left an orphan hold", rec.Code, ledger.Wallet("acc"), balance, rec.Body.String())
			}
			if _, ok := ledger.Captured("panic"); ok {
				t.Fatal("panic before provider output was captured")
			}
			if _, ok := svc.Fair.Acquire("acc", 0); !ok {
				t.Fatal("panic leaked request slot")
			}
			if _, _, replay, conflict := svc.Idem.Begin("acc", "panic", stream, time.Now()); replay || conflict {
				t.Fatal("panic leaked idempotency reservation")
			}
		})
	}
}

func TestPendingIdempotencyDoesNotExpireWhileRequestRuns(t *testing.T) {
	idem := NewIdem(time.Second)
	now := time.Now()
	idem.BeginRequest("a", "key", "first", false, now)
	if _, _, replay, conflict := idem.BeginRequest("a", "key", "second", false, now.Add(2*time.Second)); replay || !conflict {
		t.Fatal("TTL replaced a still-running request")
	}
	idem.Finish("a", "key", "gen", []byte("first answer"), now.Add(3*time.Second))
	if _, _, replay, conflict := idem.BeginRequest("a", "key", "second", false, now.Add(3*time.Second)); replay || !conflict {
		t.Fatal("late response was bound to a different request")
	}
	if raw, _, replay, conflict := idem.BeginRequest("a", "key", "first", false, now.Add(3*time.Second)); !replay || conflict || string(raw) != "first answer" {
		t.Fatal("original request lost its response")
	}
}
