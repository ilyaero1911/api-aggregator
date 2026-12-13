package gatewayruntime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/ilyaero1911/api-aggregator/internal/mockprovider"
	"github.com/ilyaero1911/api-aggregator/internal/pgledger"
)

func postgresFixture(t *testing.T, upstream string) *Runtime {
	t.Helper()
	dsn := os.Getenv("PGLEDGER_TEST_URL")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL fixture")
	}
	if os.Getenv("PGLEDGER_TEST_DISPOSABLE") != "1" {
		t.Fatal("database fixture must be disposable")
	}
	values := map[string]string{"GATEWAY_MODE": "postgres", "GATEWAY_DATABASE_URL": dsn, "GATEWAY_API_KEY": "ng_local_demo_only", "GATEWAY_UPSTREAM_URL": upstream + "/v1",
		"GATEWAY_TENANT_ID": "00000000-0000-0000-0000-000000000001", "GATEWAY_API_KEY_ID": "00000000-0000-0000-0000-000000000201", "GATEWAY_WALLET_ID": "00000000-0000-0000-0000-000000000301", "GATEWAY_AVAILABLE_ACCOUNT_ID": "00000000-0000-0000-0000-000000000402", "GATEWAY_REVENUE_ACCOUNT_ID": "00000000-0000-0000-0000-000000000403"}
	runtime, err := New(func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.Close() })
	return runtime
}

func TestPostgresGatewayReplayAfterRestartAndSSE(t *testing.T) {
	var calls atomic.Int64
	fixture := mockprovider.Handler()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); fixture.ServeHTTP(w, r) }))
	defer upstream.Close()
	runtime := postgresFixture(t, upstream.URL)
	server := httptest.NewServer(runtime.Handler)
	prefix := "runtime-" + uuid.NewString()
	request := func(server *httptest.Server, body, idem string) (int, http.Header, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", server.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer ng_local_demo_only")
		req.Header.Set("Idempotency-Key", idem)
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header, string(raw)
	}
	body := `{"model":"mock/chat","cache":true,"messages":[{"role":"user","content":"durable runtime"}]}`
	code, firstHeaders, first := request(server, body, prefix)
	if code != 200 || !strings.Contains(first, "mock response") {
		t.Fatal(code, first)
	}
	server.Close()
	runtime.Close()
	// Fresh runtime has no in-memory key/idempotency/cache state from the first instance.
	runtime = postgresFixture(t, upstream.URL)
	server = httptest.NewServer(runtime.Handler)
	defer server.Close()
	if code, headers, raw := request(server, body, prefix); code != 200 || raw != first || headers.Get("X-Generation-Id") != firstHeaders.Get("X-Generation-Id") || calls.Load() != 1 {
		t.Fatal("restart replay called upstream or changed response", code, headers, raw, calls.Load())
	}
	if code, _, raw := request(server, body, prefix+"-warm"); code != 200 {
		t.Fatal(code, raw)
	}
	if code, headers, raw := request(server, body, prefix+"-cache"); code != 200 || headers.Get("X-Cache") != "hit" || calls.Load() != 2 {
		t.Fatal("durable cache hit", code, headers, raw)
	}
	stream := strings.TrimSuffix(body, "}") + `,"stream":true}`
	code, headers, raw := request(server, stream, prefix+"-stream")
	if code != 200 || !strings.Contains(raw, "data: [DONE]") || calls.Load() != 3 {
		t.Fatal("durable SSE", code, raw, calls.Load())
	}
	if code, _, raw := request(server, stream, prefix+"-stream"); code != 400 || calls.Load() != 3 {
		t.Fatal("completed stream was charged again", code, raw)
	}
	store := runtime.Service.Store.(*pgledger.Store)
	var events, outbox, journals int
	err := store.DB.QueryRow(`SELECT (SELECT count(*) FROM neurogateway.usage_events WHERE tenant_id=$1 AND generation_id=g.id),(SELECT count(*) FROM neurogateway.outbox WHERE tenant_id=$1 AND generation_id=g.id),(SELECT count(*) FROM neurogateway.ledger_transactions WHERE tenant_id=$1 AND generation_id=g.id AND kind='capture') FROM neurogateway.generations g WHERE g.tenant_id=$1 AND g.external_id=$2`, store.Config.Tenant, headers.Get("X-Generation-Id")).Scan(&events, &outbox, &journals)
	if err != nil || events != 1 || outbox != 1 || journals != 1 {
		t.Fatal("SSE completed without exactly one durable settlement", events, outbox, journals, err)
	}
	if runtime.Service.Ledger != nil {
		t.Fatal("postgres mode retained a memory fallback")
	}
	runtime.Close()
	if code, _, raw := request(server, body, prefix+"-offline"); code != 502 {
		t.Fatal("database outage was acknowledged as success", code, raw)
	}
	ready := httptest.NewRecorder()
	runtime.Handler.ServeHTTP(ready, httptest.NewRequest("GET", "/readyz", nil))
	if ready.Code != 503 {
		t.Fatal("unavailable accounting reported ready", ready.Code)
	}
}

func TestPostgresGatewayFailureDoesNotSendSuccess(t *testing.T) {
	upstream := httptest.NewServer(mockprovider.Handler())
	defer upstream.Close()
	runtime := postgresFixture(t, upstream.URL)
	store := runtime.Service.Store.(*pgledger.Store)
	_, err := store.DB.Exec(`CREATE OR REPLACE FUNCTION neurogateway.test_http_outbox_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected HTTP outbox failure'; END; $$;CREATE TRIGGER test_http_outbox_failure BEFORE INSERT ON neurogateway.outbox FOR EACH ROW EXECUTE FUNCTION neurogateway.test_http_outbox_failure()`)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec(`DROP TRIGGER test_http_outbox_failure ON neurogateway.outbox;DROP FUNCTION neurogateway.test_http_outbox_failure()`)
	for _, stream := range []bool{false, true} {
		body := `{"model":"mock/chat","messages":[{"role":"user","content":"failure"}]}`
		if stream {
			body = strings.TrimSuffix(body, "}") + `,"stream":true}`
		}
		gen := "failed-http-" + uuid.NewString()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer ng_local_demo_only")
		req.Header.Set("X-Generation-Id", gen)
		rec := httptest.NewRecorder()
		runtime.Handler.ServeHTTP(rec, req)
		if !stream && rec.Code != 502 || strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatal("failed accounting produced success", stream, rec.Code, rec.Body.String())
		}
		var count int
		if err := store.DB.QueryRowContext(context.Background(), `SELECT count(*) FROM neurogateway.ledger_transactions t JOIN neurogateway.generations g ON g.tenant_id=t.tenant_id AND g.id=t.generation_id WHERE g.tenant_id=$1 AND g.external_id=$2`, store.Config.Tenant, gen).Scan(&count); err != nil || count != 0 {
			t.Fatal("failed response was charged", count, err)
		}
	}
}
