package wallet

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These are integration tests: they prove the ledger's money-safety guarantees
// against a real PostgreSQL, under genuine concurrency (many goroutines hitting
// the same rows at once). They are skipped unless TEST_DATABASE_URL is set, so
// `go test ./...` stays green without a database.
//
//	TEST_DATABASE_URL="postgres://wallet:wallet@localhost:5432/walletcore_test?sslmode=disable" \
//	    go test ./internal/wallet/ -run Concurren -race -v

// newTestStore connects to TEST_DATABASE_URL and resets the schema to a known
// empty state (re-seeding the topup_source system account the app relies on).
func newTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run wallet concurrency tests")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 20 // enough headroom for the concurrent goroutines below
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(context.Background(),
		`TRUNCATE users, accounts, transactions, entries RESTART IDENTITY CASCADE;
		 INSERT INTO accounts (owner_type, owner_id, name, currency, balance)
		 VALUES ('system', NULL, 'topup_source', 'THB', 0);`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	return NewStore(pool)
}

// fundedWallets creates n user wallets, each topped up to `each` satang.
func fundedWallets(t *testing.T, s *Store, n int, each int64) []int64 {
	t.Helper()
	ctx := context.Background()
	ids := make([]int64, n)
	for i := 0; i < n; i++ {
		_, acc, err := s.CreateUserWithWallet(ctx, fmt.Sprintf("u%d@test.local", i))
		if err != nil {
			t.Fatalf("create wallet %d: %v", i, err)
		}
		if _, err := s.TopUp(ctx, acc, each, fmt.Sprintf("seed-%d", i)); err != nil {
			t.Fatalf("top up wallet %d: %v", i, err)
		}
		ids[i] = acc
	}
	return ids
}

func userBalanceTotal(t *testing.T, s *Store) int64 {
	t.Helper()
	var sum int64
	if err := s.pool.QueryRow(context.Background(),
		`SELECT COALESCE(SUM(balance), 0) FROM accounts WHERE owner_type = 'user'`).Scan(&sum); err != nil {
		t.Fatalf("sum balances: %v", err)
	}
	return sum
}

func balanceOf(t *testing.T, s *Store, acc int64) int64 {
	t.Helper()
	var bal int64
	if err := s.pool.QueryRow(context.Background(),
		`SELECT balance FROM accounts WHERE id = $1`, acc).Scan(&bal); err != nil {
		t.Fatalf("balance of %d: %v", acc, err)
	}
	return bal
}

// TestConcurrentTransfers_ConserveMoney fires hundreds of transfers between a
// ring of wallets at the same time and asserts the ledger's core invariants
// still hold afterward: no money is created or destroyed, every transaction is
// balanced, and no wallet is left negative.
func TestConcurrentTransfers_ConserveMoney(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const nWallets = 8
	const perWallet = 100_000 // 1,000.00 THB in satang
	wallets := fundedWallets(t, s, nWallets, perWallet)

	want := int64(nWallets) * perWallet
	if got := userBalanceTotal(t, s); got != want {
		t.Fatalf("precondition: total=%d want=%d", got, want)
	}

	const nTransfers = 500
	var wg sync.WaitGroup
	for i := 0; i < nTransfers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			from := wallets[i%nWallets]
			to := wallets[(i+1)%nWallets] // adjacent in the ring, always != from
			// Ignore ErrInsufficientFunds: a rejected transfer is still correct,
			// it just means the invariants below must account for it (they do).
			_, _ = s.Transfer(ctx, from, to, 100, fmt.Sprintf("xfer-%d", i))
		}(i)
	}
	wg.Wait()

	// INVARIANT 1 — conservation: total money across wallets is unchanged.
	if got := userBalanceTotal(t, s); got != want {
		t.Fatalf("money changed under concurrency: total=%d want=%d (lost/created update)", got, want)
	}

	// INVARIANT 2 — double entry: every transaction's entries sum to exactly 0.
	var unbalanced int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM (
		   SELECT transaction_id FROM entries GROUP BY transaction_id HAVING SUM(amount) <> 0
		 ) bad`).Scan(&unbalanced); err != nil {
		t.Fatalf("check sum-to-zero: %v", err)
	}
	if unbalanced != 0 {
		t.Fatalf("%d transaction(s) violate the sum-to-zero invariant", unbalanced)
	}

	// INVARIANT 3 — overdraft safety: no wallet went negative.
	var negatives int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM accounts WHERE owner_type = 'user' AND balance < 0`).Scan(&negatives); err != nil {
		t.Fatalf("check negatives: %v", err)
	}
	if negatives != 0 {
		t.Fatalf("%d wallet(s) went negative under concurrency", negatives)
	}
}

// TestConcurrentTransfers_NoOverdraft hammers a single under-funded wallet with
// many simultaneous withdrawals. The SELECT … FOR UPDATE lock must serialize
// them so that exactly as many succeed as the balance allows — never more — and
// the wallet never goes negative.
func TestConcurrentTransfers_NoOverdraft(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const balance = 1_000
	const amount = 100
	const attempts = 50 // 50 * 100 = 5,000 requested against only 1,000 available

	sender := fundedWallets(t, s, 1, balance)[0]
	_, receiver, err := s.CreateUserWithWallet(ctx, "sink@test.local")
	if err != nil {
		t.Fatalf("create receiver: %v", err)
	}

	var succeeded int64
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.Transfer(ctx, sender, receiver, amount, fmt.Sprintf("od-%d", i)); err == nil {
				atomic.AddInt64(&succeeded, 1)
			}
		}(i)
	}
	wg.Wait()

	wantSuccess := int64(balance / amount) // exactly 10
	if succeeded != wantSuccess {
		t.Fatalf("expected %d successful withdrawals, got %d", wantSuccess, succeeded)
	}
	if got := balanceOf(t, s, sender); got != 0 {
		t.Fatalf("sender should be drained to exactly 0, got %d", got)
	}
	if got := balanceOf(t, s, receiver); got != wantSuccess*amount {
		t.Fatalf("receiver should hold %d, got %d", wantSuccess*amount, got)
	}
}

// TestConcurrentTransfers_Idempotent replays the *same* transfer (same
// Idempotency-Key) from many goroutines at once — the double-tap / retry-storm
// case. The UNIQUE idempotency_key must ensure the money moves exactly once and
// every caller observes the same transaction id.
func TestConcurrentTransfers_Idempotent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	const start = 1_000
	const amount = 300
	const attempts = 20
	const key = "retry-storm-key"

	sender := fundedWallets(t, s, 1, start)[0]
	_, receiver, err := s.CreateUserWithWallet(ctx, "r@test.local")
	if err != nil {
		t.Fatalf("create receiver: %v", err)
	}

	results := make([]TransferResult, attempts)
	errs := make([]error, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = s.Transfer(ctx, sender, receiver, amount, key)
		}(i)
	}
	wg.Wait()

	// Every concurrent call must succeed and report the SAME transaction id.
	var txID int64
	for i := 0; i < attempts; i++ {
		if errs[i] != nil {
			t.Fatalf("call %d errored: %v", i, errs[i])
		}
		switch {
		case txID == 0:
			txID = results[i].TransactionID
		case results[i].TransactionID != txID:
			t.Fatalf("idempotency broken: saw transaction ids %d and %d", txID, results[i].TransactionID)
		}
	}

	// Money moved exactly once.
	if got := balanceOf(t, s, sender); got != start-amount {
		t.Fatalf("sender moved more than once: got %d want %d", got, start-amount)
	}
	if got := balanceOf(t, s, receiver); got != amount {
		t.Fatalf("receiver credited more than once: got %d want %d", got, amount)
	}

	// Exactly one transfer transaction exists in the ledger.
	var count int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM transactions WHERE kind = 'transfer'`).Scan(&count); err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 transfer transaction, got %d", count)
	}
}
