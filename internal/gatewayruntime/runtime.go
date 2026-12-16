// Package gatewayruntime wires local memory or PostgreSQL Gateway settlement.
package gatewayruntime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/billing"
	"github.com/ilyaero1911/api-aggregator/gateway"
	"github.com/ilyaero1911/api-aggregator/internal/devserver"
	"github.com/ilyaero1911/api-aggregator/routing"
)

type Runtime struct {
	Addr    string
	Service *gateway.Service
	Handler http.Handler
	closeDB func() error
}

// New requires an explicit client key. Upstream is trusted process configuration;
// the client request cannot choose a URL or supply provider credentials.
func New(getenv func(string) string) (*Runtime, error) {
	value := func(name, fallback string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return fallback
	}
	key := value("GATEWAY_API_KEY", "")
	if key == "" {
		return nil, errors.New("prototype mode requires GATEWAY_API_KEY")
	}
	base := value("GATEWAY_UPSTREAM_URL", "http://127.0.0.1:8089/v1")
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("GATEWAY_UPSTREAM_URL must be an HTTP(S) base URL without credentials, query or fragment")
	}
	amount, err := strconv.ParseInt(value("GATEWAY_INITIAL_BALANCE", "10000000"), 10, 64)
	if err != nil || amount <= 0 {
		return nil, errors.New("GATEWAY_INITIAL_BALANCE must be a positive integer in internal units")
	}
	cfg, err := gateway.ConfigFrom(getenv)
	if err != nil {
		return nil, err
	}
	model := value("GATEWAY_MODEL", "mock/chat")
	keys := gateway.NewKeys(30 * time.Second)
	keys.Put(key, gateway.Key{Account: "local-prototype", Active: true, OrgActive: true, Models: []string{model}})
	ledger := billing.NewLedger()
	if err := ledger.Deposit("local-prototype", amount); err != nil {
		return nil, err
	}
	registry := routing.NewRegistry(routing.Endpoint{ID: "local-upstream", Model: model, Provider: "openai", Tools: true, Status: "up", Priority: 1, Weight: 1})
	svc := &gateway.Service{
		Keys: keys, Routes: registry, Router: routing.NewRouter(registry, time.Now), Ledger: ledger,
		Hold: billing.Kopeck, BodyLimit: cfg.BodyLimit, CallTimeout: 30 * time.Second,
		Idem: gateway.NewIdem(24 * time.Hour), Cache: gateway.NewResponseCache(), Gens: gateway.NewGenerations(),
	}
	svc.Catalog = gateway.NewCatalog()
	svc.Catalog.Reload([]gateway.ModelCard{{ID: model, Name: model, Parameters: []string{"tools"}}}, nil)
	transport := adapters.ChatHTTP{Provider: "openai", BaseURL: base, APIKey: value("GATEWAY_UPSTREAM_API_KEY", "local-mock")}
	svc.Chat = func(ctx context.Context, _ routing.Endpoint, request adapters.ChatRequest, emit func(adapters.ChatDelta) error) (adapters.Reply, error) {
		return transport.Call(ctx, request, emit)
	}
	// Expose only the connected data-plane routes. Management, abuse and other
	// APIs remain explicit 501 responses rather than partially wired operations.
	mux := http.NewServeMux()
	handler := svc.Handler()
	for _, pattern := range []string{"GET /healthz", "GET /readyz", "GET /metrics", "GET /v1/models", "GET /v1/models/", "GET /v1/key", "GET /v1/generation", "POST /v1/chat/completions"} {
		mux.Handle(pattern, handler)
	}
	mux.Handle("/", devserver.Handler("gateway"))
	runtime := &Runtime{Addr: net.JoinHostPort(value("BIND_ADDRESS", "127.0.0.1"), value("PORT", "8080")), Service: svc, Handler: mux}
	if value("GATEWAY_MODE", "") == "postgres" {
		if err := runtime.connectPostgres(getenv, key, model); err != nil {
			return nil, err
		}
	}
	return runtime, nil
}

func (r *Runtime) Close() error {
	if r.closeDB != nil {
		return r.closeDB()
	}
	return nil
}

func (r *Runtime) Run(ctx context.Context) error {
	defer r.Close()
	server := &http.Server{Addr: r.Addr, Handler: r.Handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	stopped := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdown); err != nil {
				_ = server.Close()
			}
		case <-stopped:
		}
	}()
	err := server.ListenAndServe()
	close(stopped)
	<-shutdownDone
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("prototype gateway: %w", err)
	}
	return nil
}
