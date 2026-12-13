package pgledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/ilyaero1911/api-aggregator/billing"
)

type Delivery struct {
	ID      string
	Payload []byte
}

// PublishOne marks delivery only after the publisher acknowledges. A crash
// between acknowledgement and COMMIT permits redelivery with the same event ID.
func (s *Store) PublishOne(ctx context.Context, publish func(context.Context, Delivery) error) (bool, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var delivery Delivery
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT id,payload,attempts FROM neurogateway.outbox
 WHERE tenant_id=$1 AND status='pending' AND next_attempt_at<=$2
 ORDER BY created_at,id FOR UPDATE SKIP LOCKED LIMIT 1`, s.Config.Tenant, s.Now()).Scan(&delivery.ID, &delivery.Payload, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = publish(ctx, delivery); err != nil {
		delay := time.Second << min(attempts, 6)
		_, updateErr := tx.ExecContext(ctx, `UPDATE neurogateway.outbox SET attempts=attempts+1,next_attempt_at=$3,updated_at=now() WHERE tenant_id=$1 AND id=$2`, s.Config.Tenant, delivery.ID, s.Now().Add(delay))
		if updateErr != nil {
			return true, updateErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return true, commitErr
		}
		return true, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE neurogateway.outbox SET status='published',attempts=attempts+1,published_at=now(),updated_at=now() WHERE tenant_id=$1 AND id=$2`, s.Config.Tenant, delivery.ID)
	if err != nil {
		return true, err
	}
	return true, tx.Commit()
}

// Accept records a consumer's receipt transactionally. A duplicate with changed
// content is rejected; callers must commit their projection in this transaction.
func (s *Store) Accept(ctx context.Context, consumer string, d Delivery, apply func(context.Context, *sql.Tx, []byte) error) (bool, error) {
	if consumer == "" || d.ID == "" || len(d.Payload) == 0 {
		return false, billing.ErrState
	}
	sum := sha256.Sum256(d.Payload)
	hash := hex.EncodeToString(sum[:])
	tx, err := s.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO neurogateway.usage_receipts(tenant_id,event_id,consumer,payload_sha256) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, s.Config.Tenant, d.ID, consumer, hash)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		var previous string
		if err = tx.QueryRowContext(ctx, `SELECT payload_sha256 FROM neurogateway.usage_receipts WHERE tenant_id=$1 AND event_id=$2 AND consumer=$3`, s.Config.Tenant, d.ID, consumer).Scan(&previous); err != nil {
			return false, err
		}
		if previous != hash {
			return false, billing.ErrState
		}
		return false, tx.Commit()
	}
	if apply != nil {
		if err = apply(ctx, tx, d.Payload); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}
