package billing

import (
	"context"
	"errors"
)

var ErrKeyInactive = errors.New("API key is inactive")

// ReserveRequest describes a single data-plane request. Amount is in the
// durable store's currency unit (PostgreSQL uses microkopecks, not prototype minor).
type ReserveRequest struct {
	Account, APIKey, Generation, IdempotencyKey, RequestHash, Model string
	Amount                                                          int64
	Stream                                                          bool
}

type Reservation struct {
	Generation, Lease string
	Replay            []byte
	Completed, Stream bool
}

type Settlement struct {
	Account, APIKey, Model, Provider string
	Usage                            Usage
	Amount, LatencyMS                int64
	Response                         []byte
	Stream                           bool
}

// DurableStore commits capture, usage and outbox atomically before a JSON
// response or the final SSE success marker is sent.
type DurableStore interface {
	Reserve(context.Context, ReserveRequest) (Reservation, error)
	Capture(context.Context, Reservation, Settlement) error
	Release(context.Context, string, Reservation) error
}
