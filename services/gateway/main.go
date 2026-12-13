package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/ilyaero1911/api-aggregator/internal/devserver"
	"github.com/ilyaero1911/api-aggregator/internal/gatewayruntime"
)

func main() {
	switch os.Getenv("GATEWAY_MODE") {
	case "", "foundation":
		devserver.Run("gateway", "8080")
	case "prototype", "postgres":
		runtime, err := gatewayruntime.New(os.Getenv)
		if err != nil {
			log.Fatal(err)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if err := runtime.Run(ctx); err != nil {
			log.Fatal(err)
		}
	default:
		log.Fatal("GATEWAY_MODE must be foundation, prototype or postgres")
	}
}
