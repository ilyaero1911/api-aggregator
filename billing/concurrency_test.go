package billing

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func parallelLedgerCalls(n int, fn func(int)) {
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < n; i++ {
		workers.Add(1)
		go func(id int) {
			defer workers.Done()
			<-start
			fn(id)
		}(i)
	}
	close(start)
	workers.Wait()
}

func TestConcurrentReservationsCannotOverspend(t *testing.T) {
	l := NewLedger()
	if err := l.Deposit("a", 10); err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int64
	parallelLedgerCalls(32, func(id int) {
		gen := fmt.Sprint(id)
		err := l.Authorize("a", gen, "m", 1, time.Now())
		if errors.Is(err, ErrFunds) {
			return
		}
		if err != nil {
			t.Error(err)
			return
		}
		accepted.Add(1)
		if err := l.Capture("a", gen, 1); err != nil {
			t.Error(err)
		}
		// Exercise reads while other requests still mutate ledger state.
		_ = l.Wallet("a")
		_ = l.Revenue()
		_ = l.Bonus("a")
		_ = l.Package("a")
		_ = l.Audit()
		if !l.Balanced() {
			t.Error("observed incomplete transaction")
		}
	})
	if accepted.Load() != 10 || l.Wallet("a") != 0 || l.Revenue() != 10 || !l.Balanced() {
		t.Fatal("overspent or lost capture", accepted.Load(), l.Wallet("a"), l.Revenue())
	}
}

func TestConcurrentDuplicateCaptureIsAppliedOnce(t *testing.T) {
	l := NewLedger()
	if err := l.Deposit("a", 10); err != nil {
		t.Fatal(err)
	}
	parallelLedgerCalls(32, func(int) {
		if err := l.Authorize("a", "same", "m", 1, time.Now()); err != nil {
			t.Error(err)
		}
		if err := l.Capture("a", "same", 1); err != nil {
			t.Error(err)
		}
	})
	if l.Wallet("a") != 9 || l.Revenue() != 1 || !l.Balanced() {
		t.Fatal("duplicate capture charged more than once", l.Wallet("a"), l.Revenue())
	}
}

func TestGenerationCannotBeReusedByAnotherAccount(t *testing.T) {
	for _, captured := range []bool{false, true} {
		t.Run(fmt.Sprint(captured), func(t *testing.T) {
			l := NewLedger()
			_ = l.Deposit("a", 10)
			_ = l.Deposit("b", 10)
			if err := l.Authorize("a", "same", "m", 1, time.Now()); err != nil {
				t.Fatal(err)
			}
			if captured {
				if err := l.Capture("a", "same", 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.Authorize("b", "same", "m", 1, time.Now()); !errors.Is(err, ErrState) {
				t.Fatal("foreign generation accepted", err)
			}
			if err := l.Capture("b", "same", 1); !errors.Is(err, ErrState) {
				t.Fatal("foreign capture accepted", err)
			}
			if l.Wallet("b") != 10 || !l.Balanced() {
				t.Fatal("foreign request changed balance")
			}
		})
	}
}
