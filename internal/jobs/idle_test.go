package jobs_test

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shubham-tomar/launchcrew/internal/db/sqlc"
	"github.com/shubham-tomar/launchcrew/internal/jobs"
)

// claimCounter counts ClaimJob round trips, the query an idle poll would make.
type claimCounter struct{ n atomic.Int64 }

func (c *claimCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "name: ClaimJob") {
		c.n.Add(1)
	}
	return ctx
}

func (c *claimCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// tracedPool is a second pool on the test database whose ClaimJob calls are counted.
func tracedPool(t *testing.T) (*pgxpool.Pool, *claimCounter) {
	t.Helper()
	testPool(t) // skips without DATABASE_URL and migrates
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	c := &claimCounter{}
	cfg.ConnConfig.Tracer = c
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, c
}

func startWorker(t *testing.T, w *jobs.Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

// After its linger, an idle worker stops polling, so a database that scales
// to zero is left asleep; an Enqueue in the process still runs at once.
func TestIdleWorkerStopsPollingAndEnqueueWakesIt(t *testing.T) {
	pool, claims := tracedPool(t)
	kind := kindFor(t, pool)
	ran := make(chan struct{}, 1)
	handlers := map[jobs.Kind]jobs.Handler{kind: func(context.Context, jobs.Job) error { ran <- struct{}{}; return nil }}
	startWorker(t, &jobs.Worker{Pool: pool, Handlers: handlers, ID: "idle", Concurrency: 2,
		Poll: 20 * time.Millisecond, Linger: 100 * time.Millisecond, ReapEvery: time.Hour})

	time.Sleep(300 * time.Millisecond) // past the linger
	before := claims.n.Load()
	time.Sleep(600 * time.Millisecond) // a 20 ms poll would claim ~60 times here
	if got := claims.n.Load() - before; got > 2 {
		t.Fatalf("idle worker claimed %d times in 600 ms; it should be asleep", got)
	}

	start := time.Now()
	if _, err := jobs.Enqueue(context.Background(), sqlc.New(pool), kind, nil, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("enqueue did not wake the idle worker")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("woken job took %v", d)
	}
}

// A job due later is run when it falls due, without polling in between.
func TestIdleWorkerWakesForFutureRunAt(t *testing.T) {
	pool, claims := tracedPool(t)
	kind := kindFor(t, pool)
	ran := make(chan time.Time, 1)
	handlers := map[jobs.Kind]jobs.Handler{kind: func(context.Context, jobs.Job) error { ran <- time.Now(); return nil }}
	startWorker(t, &jobs.Worker{Pool: pool, Handlers: handlers, ID: "future", Concurrency: 1,
		Poll: 20 * time.Millisecond, Linger: 50 * time.Millisecond, ReapEvery: time.Hour})

	due := time.Now().Add(800 * time.Millisecond)
	if _, err := jobs.Enqueue(context.Background(), sqlc.New(pool), kind, nil, due, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the enqueue's linger is over
	before := claims.n.Load()
	select {
	case at := <-ran:
		if at.Before(due.Add(-50 * time.Millisecond)) {
			t.Fatalf("ran %v before run_at", due.Sub(at))
		}
		if late := at.Sub(due); late > 500*time.Millisecond {
			t.Fatalf("ran %v after run_at", late)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("future job never ran")
	}
	if got := claims.n.Load() - before; got > 3 {
		t.Fatalf("worker claimed %d times while waiting for run_at", got)
	}
}

// Enqueue inside a transaction rings before the commit; the linger keeps the
// worker looking until the row is visible.
func TestEnqueueInTransactionRunsAfterCommit(t *testing.T) {
	pool := testPool(t)
	kind := kindFor(t, pool)
	ran := make(chan struct{}, 1)
	handlers := map[jobs.Kind]jobs.Handler{kind: func(context.Context, jobs.Job) error { ran <- struct{}{}; return nil }}
	startWorker(t, &jobs.Worker{Pool: pool, Handlers: handlers, ID: "tx", Concurrency: 1,
		Poll: 20 * time.Millisecond, Linger: time.Second, ReapEvery: time.Hour})
	time.Sleep(1200 * time.Millisecond) // asleep before the transaction starts

	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := jobs.Enqueue(ctx, sqlc.New(tx), kind, nil, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the woken worker finds nothing yet
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("job enqueued in a transaction was missed")
	}
}
