// Package pgledger provides tenant-scoped PostgreSQL settlement for Gateway.
package pgledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ilyaero1911/api-aggregator/billing"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type Config struct {
	Tenant, APIKey, Wallet, Available, Revenue, SecretHash string
	LeaseDuration                                          time.Duration
}

type Store struct {
	DB     *sql.DB
	Config Config
	Now    func() time.Time
}

func New(ctx context.Context, db *sql.DB, cfg Config) (*Store, error) {
	if db == nil {
		return nil, errors.New("PostgreSQL connection is required")
	}
	for _, id := range []string{cfg.Tenant, cfg.APIKey, cfg.Wallet, cfg.Available, cfg.Revenue} {
		if _, err := uuid.Parse(id); err != nil {
			return nil, errors.New("invalid PostgreSQL settlement identity")
		}
	}
	if cfg.SecretHash == "" {
		return nil, errors.New("API key hash is required")
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 2 * time.Minute
	}
	s := &Store{DB: db, Config: cfg, Now: time.Now}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ok bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM neurogateway.wallets w
 JOIN neurogateway.api_keys k ON k.tenant_id=w.tenant_id AND k.id=$3
 JOIN neurogateway.ledger_accounts a ON a.tenant_id=w.tenant_id AND a.id=$4
 JOIN neurogateway.ledger_accounts r ON r.tenant_id=w.tenant_id AND r.id=$5
 WHERE w.tenant_id=$1 AND w.id=$2 AND w.deleted_at IS NULL
 AND k.enabled AND k.deleted_at IS NULL AND k.secret_hash=$6
 AND ((k.organization_id IS NOT NULL AND k.organization_id=w.organization_id) OR
      (k.organization_id IS NULL AND k.user_id=w.user_id))
 AND a.wallet_id=w.id AND a.kind='liability' AND a.currency=w.currency
 AND r.kind='revenue' AND r.currency=w.currency AND r.wallet_id IS NULL)`, cfg.Tenant, cfg.Wallet, cfg.APIKey, cfg.Available, cfg.Revenue, cfg.SecretHash).Scan(&ok)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("settlement wallet, accounts or API key do not match")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) begin(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true)`, s.Config.Tenant); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Store) lockWallet(ctx context.Context, tx *sql.Tx) error {
	var id string
	return tx.QueryRowContext(ctx, `SELECT id FROM neurogateway.wallets
 WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL FOR UPDATE`, s.Config.Tenant, s.Config.Wallet).Scan(&id)
}

func (s *Store) Reserve(ctx context.Context, r billing.ReserveRequest) (billing.Reservation, error) {
	var out billing.Reservation
	out.Stream = r.Stream
	if r.Account != s.Config.Tenant || r.APIKey != s.Config.APIKey || r.Generation == "" || len(r.Generation) > 255 || len(r.IdempotencyKey) > 255 || r.RequestHash == "" || r.Model == "" || r.Amount <= 0 {
		return out, billing.ErrState
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = s.lockWallet(ctx, tx); err != nil {
		return out, err
	}
	var keyEnabled bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM neurogateway.api_keys k JOIN neurogateway.wallets w ON w.tenant_id=k.tenant_id
 WHERE k.tenant_id=$1 AND k.id=$2 AND k.secret_hash=$3 AND k.enabled AND k.deleted_at IS NULL AND w.id=$4
 AND ((k.organization_id IS NOT NULL AND k.organization_id=w.organization_id) OR (k.organization_id IS NULL AND k.user_id=w.user_id)))`, r.Account, r.APIKey, s.Config.SecretHash, s.Config.Wallet).Scan(&keyEnabled); err != nil {
		return out, err
	}
	if !keyEnabled {
		return out, billing.ErrKeyInactive
	}
	now := s.Now()
	// Expired leases are recovered under the same wallet lock used by reserves.
	_, err = tx.ExecContext(ctx, `WITH expired AS (
 UPDATE neurogateway.holds SET status='released',updated_at=$3
 WHERE tenant_id=$1 AND wallet_id=$2 AND status='held' AND expires_at<=$3 RETURNING generation_id)
 UPDATE neurogateway.generations SET status='released',updated_at=$3
 WHERE tenant_id=$1 AND status='held' AND id IN(SELECT generation_id FROM expired)`, r.Account, s.Config.Wallet, now)
	if err != nil {
		return out, err
	}
	identity := "generation:" + r.Generation
	if r.IdempotencyKey != "" {
		identity = "idempotency:" + r.IdempotencyKey
	}
	identity = "wallet:" + s.Config.Wallet + ":key:" + r.APIKey + ":" + identity
	var id, status, hash string
	var stream bool
	var response []byte
	err = tx.QueryRowContext(ctx, `SELECT id,external_id,status,request_hash,response_body,response_stream
 FROM neurogateway.generations WHERE tenant_id=$1 AND idempotency_key=$2 FOR UPDATE`, r.Account, identity).Scan(&id, &out.Generation, &status, &hash, &response, &stream)
	if err == nil {
		if hash != r.RequestHash {
			return out, billing.ErrState
		}
		if status == "captured" {
			if !stream && !json.Valid(response) {
				return out, billing.ErrState
			}
			out.Completed = true
			out.Stream = stream
			out.Replay = response
			return out, tx.Commit()
		}
		if status == "held" {
			return out, billing.ErrState
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		id = uuid.NewString()
		out.Generation = r.Generation
		_, err = tx.ExecContext(ctx, `INSERT INTO neurogateway.generations(tenant_id,id,api_key_id,wallet_id,model,idempotency_key,request_hash,status,external_id,response_stream)
 VALUES($1,$2,$3,$4,$5,$6,$7,'released',$8,$9)`, r.Account, id, r.APIKey, s.Config.Wallet, r.Model, identity, r.RequestHash, r.Generation, r.Stream)
		if err != nil {
			return out, err
		}
	} else {
		return out, err
	}
	var available int64
	err = tx.QueryRowContext(ctx, `SELECT -COALESCE((SELECT sum(amount_microkopecks) FROM neurogateway.ledger_entries WHERE tenant_id=$1 AND account_id=$2),0)
 -COALESCE((SELECT sum(amount_microkopecks) FROM neurogateway.holds WHERE tenant_id=$1 AND wallet_id=$3 AND status='held'),0)`, r.Account, s.Config.Available, s.Config.Wallet).Scan(&available)
	if err != nil {
		return out, err
	}
	if available < r.Amount {
		if err := tx.Commit(); err != nil {
			return out, err
		}
		return out, billing.ErrFunds
	}
	out.Lease = uuid.NewString()
	_, err = tx.ExecContext(ctx, `INSERT INTO neurogateway.holds(tenant_id,generation_id,wallet_id,amount_microkopecks,status,expires_at,lease_id)
 VALUES($1,$2,$3,$4,'held',$5,$6) ON CONFLICT(tenant_id,generation_id) DO UPDATE
 SET amount_microkopecks=EXCLUDED.amount_microkopecks,status='held',expires_at=EXCLUDED.expires_at,lease_id=EXCLUDED.lease_id,updated_at=$7`, r.Account, id, s.Config.Wallet, r.Amount, now.Add(s.Config.LeaseDuration), out.Lease, now)
	if err != nil {
		return out, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE neurogateway.generations SET status='held',finished_at=NULL,updated_at=$3 WHERE tenant_id=$1 AND id=$2`, r.Account, id, now)
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func (s *Store) Capture(ctx context.Context, r billing.Reservation, c billing.Settlement) error {
	if c.Account != s.Config.Tenant || c.APIKey != s.Config.APIKey || c.Provider == "" || c.Model == "" || c.Amount <= 0 || c.LatencyMS < 0 || c.LatencyMS > 2147483647 || (!c.Stream && !json.Valid(c.Response)) {
		return billing.ErrState
	}
	for _, n := range []int64{c.Usage.Input, c.Usage.Output, c.Usage.CacheRead, c.Usage.Reasoning} {
		if n < 0 || n > 2147483647 {
			return billing.ErrAmount
		}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockWallet(ctx, tx); err != nil {
		return err
	}
	var id, status, lease, model string
	var stream bool
	var held int64
	err = tx.QueryRowContext(ctx, `SELECT g.id,g.status,h.lease_id,h.amount_microkopecks,g.model,g.response_stream FROM neurogateway.generations g
 JOIN neurogateway.holds h ON h.tenant_id=g.tenant_id AND h.generation_id=g.id
 WHERE g.tenant_id=$1 AND g.external_id=$2 AND g.api_key_id=$3 AND g.wallet_id=$4 FOR UPDATE OF g,h`, c.Account, r.Generation, c.APIKey, s.Config.Wallet).Scan(&id, &status, &lease, &held, &model, &stream)
	if err != nil {
		return err
	}
	if lease != r.Lease || model != c.Model || stream != c.Stream {
		return billing.ErrState
	}
	if status == "captured" {
		return tx.Commit()
	}
	if status != "held" || c.Amount > held {
		return billing.ErrState
	}
	journal, event := uuid.NewString(), uuid.NewString()
	_, err = tx.ExecContext(ctx, `INSERT INTO neurogateway.ledger_transactions(tenant_id,id,generation_id,kind,external_id) VALUES($1,$2,$3,'capture',$4)`, c.Account, journal, id, "gateway:"+r.Generation)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO neurogateway.ledger_entries(tenant_id,transaction_id,account_id,line_no,amount_microkopecks)
 VALUES($1,$2,$3,1,$5::bigint),($1,$2,$4,2,-$5::bigint)`, c.Account, journal, s.Config.Available, s.Config.Revenue, c.Amount)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO neurogateway.usage_events(tenant_id,id,generation_id,api_key_id,provider,model,prompt_tokens,completion_tokens,cached_tokens,reasoning_tokens,latency_ms,amount_microkopecks)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, c.Account, event, id, c.APIKey, c.Provider, c.Model, c.Usage.Input, c.Usage.Output, c.Usage.CacheRead, c.Usage.Reasoning, c.LatencyMS, c.Amount)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"event_id": event, "tenant_id": c.Account, "generation_id": r.Generation, "api_key_id": c.APIKey, "model": c.Model, "provider": c.Provider, "prompt_tokens": c.Usage.Input, "completion_tokens": c.Usage.Output, "cached_tokens": c.Usage.CacheRead, "reasoning_tokens": c.Usage.Reasoning, "latency_ms": c.LatencyMS, "amount_microkopecks": strconv.FormatInt(c.Amount, 10)})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO neurogateway.outbox(tenant_id,id,generation_id,event_type,payload) VALUES($1,$2,$3,'usage.captured.v1',$4::jsonb)`, c.Account, event, id, string(payload))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE neurogateway.holds SET status='captured',updated_at=now() WHERE tenant_id=$1 AND generation_id=$2 AND lease_id=$3`, c.Account, id, r.Lease)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE neurogateway.generations SET status='captured',finished_at=now(),updated_at=now(),response_body=$3,response_stream=$4 WHERE tenant_id=$1 AND id=$2`, c.Account, id, c.Response, c.Stream)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Release(ctx context.Context, account string, r billing.Reservation) error {
	if account != s.Config.Tenant {
		return billing.ErrState
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockWallet(ctx, tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `WITH released AS (
 UPDATE neurogateway.holds h SET status='released',updated_at=now() FROM neurogateway.generations g
 WHERE h.tenant_id=$1 AND g.tenant_id=h.tenant_id AND g.id=h.generation_id AND g.external_id=$2
 AND h.lease_id=$3 AND h.status='held' RETURNING h.generation_id)
 UPDATE neurogateway.generations SET status='released',finished_at=now(),updated_at=now()
 WHERE tenant_id=$1 AND status='held' AND id IN(SELECT generation_id FROM released)`, account, r.Generation, r.Lease)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) String() string {
	return fmt.Sprintf("PostgreSQL settlement tenant %s", s.Config.Tenant)
}

func (s *Store) Ready(ctx context.Context) error { return s.DB.PingContext(ctx) }
