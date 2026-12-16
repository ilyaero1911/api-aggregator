// A loopback-only SDK contract fixture. It never calls a real model or tool.
package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/billing"
	"github.com/ilyaero1911/api-aggregator/gateway"
	"github.com/ilyaero1911/api-aggregator/routing"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	keys := gateway.NewKeys(time.Minute)
	keys.Put("fixture-key", gateway.Key{Account: "fixture", Active: true, OrgActive: true})
	ledger := billing.NewLedger()
	if err := ledger.Deposit("fixture", 1_000_000); err != nil {
		panic(err)
	}
	routes := routing.NewRegistry(routing.Endpoint{ID: "fixture", Model: "gpt-fixture", Provider: "fixture", Tools: true, Priority: 1, Weight: 1})
	svc := &gateway.Service{Keys: keys, Ledger: ledger, Routes: routes, Router: routing.NewRouter(routes, time.Now), BodyLimit: 1 << 20, CallTimeout: time.Second}
	svc.Chat = func(_ context.Context, _ routing.Endpoint, r adapters.ChatRequest, emit func(adapters.ChatDelta) error) (adapters.Reply, error) {
		reply := adapters.Reply{Text: "20 C", Finish: "stop", Usage: adapters.Usage{Input: 3, Output: 2}}
		if r.Messages[len(r.Messages)-1].Role != "tool" {
			reply.Text = ""
			reply.Finish = "tool_calls"
			reply.ToolCalls = []adapters.ToolCall{{ID: "call_weather", Type: "function", Function: adapters.CalledFunction{Name: "weather", Arguments: `{"city":"Moscow"}`}}}
		}
		if emit != nil {
			if len(reply.ToolCalls) > 0 {
				for _, delta := range []adapters.ChatDelta{{ToolCalls: []adapters.ToolDelta{{Index: 0, ID: "call_weather", Type: "function", Function: adapters.CalledFunction{Name: "weather", Arguments: `{"city":`}}}}, {ToolCalls: []adapters.ToolDelta{{Index: 0, Function: adapters.CalledFunction{Arguments: `"Moscow"}`}}}}} {
					if err := emit(delta); err != nil {
						return reply, err
					}
				}
			} else if err := emit(adapters.ChatDelta{Content: reply.Text}); err != nil {
				return reply, err
			}
		}
		return reply, nil
	}
	server := httptest.NewServer(svc.Handler())
	defer server.Close()
	fmt.Println(server.URL + "/v1")
	<-ctx.Done()
}
