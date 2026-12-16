package gatewayruntime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ilyaero1911/api-aggregator/gateway"
	"github.com/ilyaero1911/api-aggregator/internal/pgledger"
)

func (r *Runtime) connectPostgres(getenv func(string) string, key, model string) error {
	required := []string{"GATEWAY_DATABASE_URL", "GATEWAY_TENANT_ID", "GATEWAY_API_KEY_ID", "GATEWAY_WALLET_ID", "GATEWAY_AVAILABLE_ACCOUNT_ID", "GATEWAY_REVENUE_ACCOUNT_ID"}
	for _, name := range required {
		if strings.TrimSpace(getenv(name)) == "" {
			return fmt.Errorf("postgres mode requires %s", name)
		}
	}
	hold := int64(10000)
	if raw := strings.TrimSpace(getenv("GATEWAY_HOLD_MICROKOPECKS")); raw != "" {
		var err error
		hold, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || hold <= 0 {
			return errors.New("GATEWAY_HOLD_MICROKOPECKS must be a positive integer")
		}
	}
	db, err := sql.Open("pgx", getenv("GATEWAY_DATABASE_URL"))
	if err != nil {
		return errors.New("invalid PostgreSQL connection configuration")
	}
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxIdleTime(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store, err := pgledger.New(ctx, db, pgledger.Config{Tenant: getenv("GATEWAY_TENANT_ID"), APIKey: getenv("GATEWAY_API_KEY_ID"), Wallet: getenv("GATEWAY_WALLET_ID"), Available: getenv("GATEWAY_AVAILABLE_ACCOUNT_ID"), Revenue: getenv("GATEWAY_REVENUE_ACCOUNT_ID"), SecretHash: gateway.HashKey(key)})
	if err != nil {
		db.Close()
		return errors.New("PostgreSQL settlement configuration or connection failed")
	}
	r.Service.Keys.Put(key, gateway.Key{ID: store.Config.APIKey, Account: store.Config.Tenant, Active: true, OrgActive: true, Models: []string{model}})
	r.Service.Store = store
	r.Service.Ledger = nil // PostgreSQL failures must never fall back to memory.
	r.Service.Hold = hold
	r.closeDB = db.Close
	return nil
}
