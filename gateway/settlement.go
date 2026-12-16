package gateway

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/ilyaero1911/api-aggregator/adapters"
	"github.com/ilyaero1911/api-aggregator/apierr"
	"github.com/ilyaero1911/api-aggregator/billing"
)

type requestStartKey struct{}

func (s *Service) reserve(w http.ResponseWriter, r *http.Request, key Key, body chatRequest, gen, hash string, amount int64) (billing.Reservation, bool) {
	if s.Store == nil {
		return billing.Reservation{Generation: gen, Stream: body.Stream}, s.authorize(w, key.Account, gen, body.Model, amount)
	}
	reservation, err := s.Store.Reserve(r.Context(), billing.ReserveRequest{Account: key.Account, APIKey: key.ID, Generation: gen, IdempotencyKey: r.Header.Get("Idempotency-Key"), RequestHash: hash, Model: body.Model, Amount: amount, Stream: body.Stream})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrKeyInactive):
			writeErr(w, apierr.New(apierr.InvalidAPIKey, ""))
		case errors.Is(err, billing.ErrFunds):
			writeErr(w, apierr.New(apierr.InsufficientBalance, ""))
		case errors.Is(err, billing.ErrState):
			writeErr(w, apierr.New(apierr.InvalidRequest, "запрос конфликтует с существующей генерацией"))
		default:
			writeErr(w, apierr.New(apierr.ProviderError, "учёт недоступен"))
		}
		return reservation, false
	}
	if reservation.Completed {
		if reservation.Stream {
			writeErr(w, apierr.New(apierr.InvalidRequest, "завершённый поток нельзя воспроизвести"))
			return reservation, false
		}
		w.Header().Set("X-Generation-Id", reservation.Generation)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(reservation.Replay)
		return reservation, false
	}
	return reservation, true
}

func (s *Service) settle(ctx context.Context, key Key, body chatRequest, provider string, reply adapters.Reply, reservation billing.Reservation, amount int64, response []byte) error {
	if s.Store == nil {
		return s.Ledger.Capture(key.Account, reservation.Generation, amount)
	}
	// Client cancellation must not cancel the final accounting transaction.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	latency := int64(0)
	if start, ok := ctx.Value(requestStartKey{}).(time.Time); ok {
		latency = max(0, s.now().Sub(start).Milliseconds())
	}
	return s.Store.Capture(commit, reservation, billing.Settlement{Account: key.Account, APIKey: key.ID, Model: body.Model, Provider: provider, Usage: billing.Usage{Input: reply.Usage.Input, Output: reply.Usage.Output, CacheRead: reply.Usage.CacheRead, Reasoning: reply.Usage.Reasoning}, Amount: amount, LatencyMS: latency, Response: response, Stream: body.Stream})
}

func (s *Service) release(ctx context.Context, account string, reservation billing.Reservation) {
	if s.Store == nil {
		_ = s.Ledger.Release(account, reservation.Generation)
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.Store.Release(cleanup, account, reservation)
}
