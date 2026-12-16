package pgledger

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ilyaero1911/api-aggregator/billing"
)

func testConfig() Config {
	return Config{
		Tenant: "00000000-0000-0000-0000-000000000001", APIKey: "00000000-0000-0000-0000-000000000201",
		Wallet: "00000000-0000-0000-0000-000000000301", Available: "00000000-0000-0000-0000-000000000402", Revenue: "00000000-0000-0000-0000-000000000403",
		SecretHash: "b02f791330f6e3b7eb05aa9b77ddb1657e115802f6331b9241c507481eb7fdd4",
	}
}

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("PGLEDGER_TEST_URL")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL fixture")
	}
	if os.Getenv("PGLEDGER_TEST_DISPOSABLE") != "1" {
		t.Fatal("database fixture must be explicitly disposable")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	s, err := New(context.Background(), db, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func reserve(t *testing.T, s *Store, name string) billing.Reservation {
	t.Helper()
	r, err := s.Reserve(context.Background(), billing.ReserveRequest{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Generation: name, IdempotencyKey: name, RequestHash: "hash:" + name, Model: "mock/chat", Amount: 10000})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func settlement(s *Store) billing.Settlement {
	return billing.Settlement{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Model: "mock/chat", Provider: "local-mock", Usage: billing.Usage{Input: 3, Output: 2}, Amount: 700, Response: []byte(`{"id":"persisted","choices":[{"message":{"content":"ok"}}]}`)}
}

func assertOneSettlement(t *testing.T, s *Store, generation string) {
	t.Helper()
	var journal, events, outbox int
	err := s.DB.QueryRow(`SELECT
 (SELECT count(*) FROM neurogateway.ledger_transactions t WHERE t.tenant_id=g.tenant_id AND t.generation_id=g.id AND t.kind='capture'),
 (SELECT count(*) FROM neurogateway.usage_events u WHERE u.tenant_id=g.tenant_id AND u.generation_id=g.id),
 (SELECT count(*) FROM neurogateway.outbox o WHERE o.tenant_id=g.tenant_id AND o.generation_id=g.id)
 FROM neurogateway.generations g WHERE g.tenant_id=$1 AND g.external_id=$2`, s.Config.Tenant, generation).Scan(&journal, &events, &outbox)
	if err != nil {
		t.Fatal(err)
	}
	if journal != 1 || events != 1 || outbox != 1 {
		t.Fatal("settlement is not one-to-one", journal, events, outbox)
	}
	var sum int64
	if err = s.DB.QueryRow(`SELECT COALESCE(sum(e.amount_microkopecks),0) FROM neurogateway.ledger_entries e JOIN neurogateway.ledger_transactions t ON t.tenant_id=e.tenant_id AND t.id=e.transaction_id JOIN neurogateway.generations g ON g.tenant_id=t.tenant_id AND g.id=t.generation_id WHERE g.tenant_id=$1 AND g.external_id=$2`, s.Config.Tenant, generation).Scan(&sum); err != nil || sum != 0 {
		t.Fatal("unbalanced capture", sum, err)
	}
}

func TestPostgresAtomicCaptureReplayAndRollback(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	name := "capture-" + uuid.NewString()
	r := reserve(t, s, name)
	charge := settlement(s)
	if err := s.Capture(ctx, r, charge); err != nil {
		t.Fatal(err)
	}
	if err := s.Capture(ctx, r, charge); err != nil {
		t.Fatal("duplicate capture", err)
	}
	assertOneSettlement(t, s, name)
	reopened := testStore(t)
	replay, err := reopened.Reserve(ctx, billing.ReserveRequest{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Generation: "another-generation", IdempotencyKey: name, RequestHash: "hash:" + name, Model: "mock/chat", Amount: 10000})
	if err != nil || !replay.Completed || string(replay.Replay) != string(charge.Response) || replay.Generation != name {
		t.Fatal("replay after reconnect failed", replay, err)
	}
	if _, err = reopened.Reserve(ctx, billing.ReserveRequest{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Generation: name, IdempotencyKey: name, RequestHash: "different", Model: "mock/chat", Amount: 10000}); !errors.Is(err, billing.ErrState) {
		t.Fatal("changed request replayed", err)
	}
	// An outbox failure must roll back money, usage and generation status together.
	failed := "rollback-" + uuid.NewString()
	held := reserve(t, s, failed)
	_, err = s.DB.Exec(`CREATE OR REPLACE FUNCTION neurogateway.test_outbox_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected outbox failure'; END; $$;
 CREATE TRIGGER test_outbox_failure BEFORE INSERT ON neurogateway.outbox FOR EACH ROW EXECUTE FUNCTION neurogateway.test_outbox_failure()`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Capture(ctx, held, charge); err == nil {
		t.Fatal("injected outbox failure succeeded")
	}
	if _, err = s.DB.Exec(`DROP TRIGGER test_outbox_failure ON neurogateway.outbox;DROP FUNCTION neurogateway.test_outbox_failure()`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.DB.QueryRow(`SELECT count(*) FROM neurogateway.ledger_transactions t JOIN neurogateway.generations g ON g.tenant_id=t.tenant_id AND g.id=t.generation_id WHERE g.tenant_id=$1 AND g.external_id=$2`, s.Config.Tenant, failed).Scan(&count); err != nil || count != 0 {
		t.Fatal("failed outbox left money posted", count, err)
	}
	if err = s.Capture(ctx, held, charge); err != nil {
		t.Fatal("retry after rollback", err)
	}
	assertOneSettlement(t, s, failed)
}

func TestPostgresLeaseRecoveryAndIsolation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	name := "lease-" + uuid.NewString()
	old := reserve(t, s, name)
	s.Now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	current, err := s.Reserve(ctx, billing.ReserveRequest{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Generation: name, IdempotencyKey: name, RequestHash: "hash:" + name, Model: "mock/chat", Amount: 10000})
	if err != nil || current.Lease == old.Lease {
		t.Fatal("expired lease not recovered", err)
	}
	if err = s.Release(ctx, s.Config.Tenant, old); err != nil {
		t.Fatal(err)
	}
	if err = s.Capture(ctx, old, settlement(s)); !errors.Is(err, billing.ErrState) {
		t.Fatal("stale owner captured", err)
	}
	if err = s.Capture(ctx, current, settlement(s)); err != nil {
		t.Fatal("late release destroyed current lease", err)
	}
	foreign := settlement(s)
	foreign.Account = "00000000-0000-0000-0000-000000000002"
	if err = s.Capture(ctx, current, foreign); !errors.Is(err, billing.ErrState) {
		t.Fatal("foreign tenant captured", err)
	}
	assertOneSettlement(t, s, name)
}

func TestPostgresOutboxRedeliveryAndConsumerReceipt(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	r := reserve(t, s, "relay-"+uuid.NewString())
	if err := s.Capture(ctx, r, settlement(s)); err != nil {
		t.Fatal(err)
	}
	var delivered Delivery
	crash := errors.New("lost publisher acknowledgement")
	worked, err := s.PublishOne(ctx, func(_ context.Context, d Delivery) error { delivered = d; return crash })
	if !worked || !errors.Is(err, crash) {
		t.Fatal("failed delivery not retained", worked, err)
	}
	applied := 0
	project := func(context.Context, *sql.Tx, []byte) error { applied++; return nil }
	if ok, err := s.Accept(ctx, "test-consumer", delivered, project); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s = testStore(t)
	s.Now = func() time.Time { return time.Now().Add(time.Minute) }
	// Other pending test events can precede this one; drain them without fabricating receipts.
	found := false
	for i := 0; i < 20 && !found; i++ {
		worked, err = s.PublishOne(ctx, func(ctx context.Context, d Delivery) error {
			if d.ID == delivered.ID {
				found = true
			}
			return nil
		})
		if err != nil || !worked {
			t.Fatal("pending delivery disappeared", worked, err)
		}
	}
	if !found {
		t.Fatal("lost acknowledged-but-unmarked event")
	}
	if ok, err := s.Accept(ctx, "test-consumer", delivered, project); ok || err != nil || applied != 1 {
		t.Fatal("consumer projected duplicate", ok, applied, err)
	}
	corrupt := delivered
	corrupt.Payload = []byte(`{"changed":true}`)
	if _, err = s.Accept(ctx, "test-consumer", corrupt, project); !errors.Is(err, billing.ErrState) {
		t.Fatal("event identity accepted changed content", err)
	}
}

func TestPostgresConcurrentDuplicateCapture(t *testing.T) {
	if os.Getenv("PGLEDGER_TEST_SERIAL") == "1" {
		t.Skip("real PostgreSQL is required for concurrent transaction evidence")
	}
	s := testStore(t)
	s.DB.SetMaxOpenConns(16)
	r := reserve(t, s, "parallel-"+uuid.NewString())
	var group sync.WaitGroup
	for i := 0; i < 16; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := s.Capture(context.Background(), r, settlement(s)); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	assertOneSettlement(t, s, r.Generation)
}

func TestPostgresProcessCrashAfterCommit(t *testing.T) {
	s := testStore(t)
	name := "crash-" + uuid.NewString()
	child := exec.Command(os.Args[0], "-test.run=^TestPostgresProcessChild$")
	child.Env = append(os.Environ(), "PGLEDGER_CRASH_GENERATION="+name)
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatal("child did not reach crash point", err, string(output))
	}
	replay, err := s.Reserve(context.Background(), billing.ReserveRequest{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Generation: "retry", IdempotencyKey: name, RequestHash: "hash:" + name, Model: "mock/chat", Amount: 10000})
	if err != nil || !replay.Completed {
		t.Fatal("crash lost committed response", replay, err)
	}
	assertOneSettlement(t, s, name)
}

func TestPostgresProcessChild(t *testing.T) {
	name := os.Getenv("PGLEDGER_CRASH_GENERATION")
	if name == "" {
		t.Skip("subprocess helper")
	}
	s := testStore(t)
	r := reserve(t, s, name)
	if err := s.Capture(context.Background(), r, settlement(s)); err != nil {
		t.Fatal(err)
	}
	os.Exit(23) // Deliberately skip defer/Close after a committed transaction.
}

func TestPostgresParallelReservesCannotOverspend(t *testing.T) {
	if os.Getenv("PGLEDGER_TEST_SERIAL") == "1" {
		t.Skip("requires real PostgreSQL concurrent transactions")
	}
	s := testStore(t)
	s.DB.SetMaxOpenConns(16)
	ctx := context.Background()
	var balance int64
	if err := s.DB.QueryRow(`SELECT -sum(amount_microkopecks) FROM neurogateway.ledger_entries WHERE tenant_id=$1 AND account_id=$2`, s.Config.Tenant, s.Config.Available).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int64
	var group sync.WaitGroup
	winners := make(chan billing.Reservation, 16)
	for i := 0; i < 16; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			name := "funds-" + uuid.NewString()
			r, err := s.Reserve(ctx, billing.ReserveRequest{Account: s.Config.Tenant, APIKey: s.Config.APIKey, Generation: name, RequestHash: name, Model: "mock/chat", Amount: balance})
			if errors.Is(err, billing.ErrFunds) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			accepted.Add(1)
			winners <- r
		}()
	}
	group.Wait()
	close(winners)
	for r := range winners {
		if err := s.Release(ctx, s.Config.Tenant, r); err != nil {
			t.Error(err)
		}
	}
	if accepted.Load() != 1 {
		t.Fatal("concurrent requests overspent available funds", accepted.Load())
	}
}

func TestPostgresConsumerProjectionIsAtomic(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	delivery := Delivery{ID: uuid.NewString(), Payload: []byte(`{"synthetic":true}`)}
	action := "projection-" + uuid.NewString()
	apply := func(ctx context.Context, tx *sql.Tx, _ []byte) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO neurogateway.audit_log(tenant_id,action,entity_type,entity_id) VALUES($1,$2,'test-usage',$3)`, s.Config.Tenant, action, delivery.ID)
		return err
	}
	if _, err := s.Accept(ctx, "atomic-test", delivery, func(ctx context.Context, tx *sql.Tx, payload []byte) error {
		if err := apply(ctx, tx, payload); err != nil {
			return err
		}
		return billing.ErrState
	}); !errors.Is(err, billing.ErrState) {
		t.Fatal("projection failure ignored", err)
	}
	var rows int
	if err := s.DB.QueryRow(`SELECT count(*) FROM neurogateway.audit_log WHERE tenant_id=$1 AND action=$2`, s.Config.Tenant, action).Scan(&rows); err != nil || rows != 0 {
		t.Fatal("failed projection was committed", rows, err)
	}
	if ok, err := s.Accept(ctx, "atomic-test", delivery, apply); !ok || err != nil {
		t.Fatal("failed receipt blocked retry", ok, err)
	}
	if ok, err := s.Accept(ctx, "atomic-test", delivery, apply); ok || err != nil {
		t.Fatal("duplicate projection accepted", ok, err)
	}
	if err := s.DB.QueryRow(`SELECT count(*) FROM neurogateway.audit_log WHERE tenant_id=$1 AND action=$2`, s.Config.Tenant, action).Scan(&rows); err != nil || rows != 1 {
		t.Fatal("projection was applied more than once", rows, err)
	}
}
