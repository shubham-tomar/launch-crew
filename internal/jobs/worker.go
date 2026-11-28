package jobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shubham-tomar/launchcrew/internal/db/sqlc"
)

const (
	jobTimeout    = 10 * time.Minute
	maxErrorLen   = 2000
	backoffBase   = 10 * time.Second
	defaultPoll   = time.Second
	defaultReap   = time.Minute
	defaultLinger = 30 * time.Second
	defaultConcs  = 2
	settleTries   = 3
	settleGap     = 100 * time.Millisecond
	staleAfter    = jobTimeout + 2*time.Minute
	maxAttempts   = 5 // matches FailJob's dead-letter threshold
	// maxIdle caps one idle sleep. It is a safety net, not a schedule: the
	// worker wakes for the next run_at and for every Enqueue in the process.
	maxIdle = 12 * time.Hour
	// maxErrWait caps the backoff while the database keeps failing.
	maxErrWait = time.Minute
)

// Worker runs jobs from the queue without polling the database while idle,
// so a database that scales to zero can stay asleep. Each goroutine claims
// until the queue is drained, keeps checking every Poll for Linger after
// its last job or wake-up, then sleeps until the next job's run_at. Enqueue
// and Retry in the same process wake it at once.
type Worker struct {
	Pool        *pgxpool.Pool
	Handlers    map[Kind]Handler
	ID          string
	Concurrency int
	// Poll is the gap between claims while lingering; a second when zero.
	Poll time.Duration
	// Linger is how long the worker keeps polling after its last job or
	// wake-up, 30 s when zero. It covers jobs enqueued inside a transaction:
	// their wake-up rings before the commit makes the row visible.
	Linger time.Duration
	// ReapEvery is the least time between stale-lock reaps; a minute when zero.
	ReapEvery time.Duration
}

// Run processes jobs until ctx is cancelled, then waits for in-flight jobs.
// Stale locks are reaped once at start, then at most every ReapEvery and only
// while the worker is already awake; never on an idle poll that is not due.
func (w *Worker) Run(ctx context.Context) error {
	n := w.Concurrency
	if n <= 0 {
		n = defaultConcs
	}
	poll := w.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	linger := w.Linger
	if linger <= 0 {
		linger = defaultLinger
	}
	reapEvery := w.ReapEvery
	if reapEvery <= 0 {
		reapEvery = defaultReap
	}
	q := sqlc.New(w.Pool)
	r := &reaper{q: q, every: reapEvery}
	r.reap(ctx)
	var wg sync.WaitGroup
	for i := 1; i <= n; i++ {
		lockedBy := fmt.Sprintf("%s-%d", w.ID, i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.loop(ctx, q, r, lockedBy, poll, linger)
		}()
	}
	wg.Wait()
	return nil
}

func (w *Worker) loop(ctx context.Context, q *sqlc.Queries, r *reaper, lockedBy string, poll, linger time.Duration) {
	active := time.Now()
	errs := 0
	backoff := func() time.Duration {
		errs++
		return min(poll<<min(errs-1, 10), maxErrWait)
	}
	for ctx.Err() == nil {
		// Take the bell before looking at the queue, so an Enqueue that
		// lands between the look and the sleep still wakes this goroutine.
		rung := wake.wait()
		handled, err := RunOnce(ctx, q, w.Handlers, lockedBy)
		if handled && err == nil {
			active, errs = time.Now(), 0
			r.due(ctx)
			continue
		}
		var d time.Duration
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			log.Printf("jobs: %s: %v", lockedBy, err)
			d = backoff()
		case time.Since(active) < linger:
			d = poll
		default:
			r.due(ctx)
			if d, err = idleFor(ctx, q, poll); err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("jobs: %s: next run: %v", lockedBy, err)
				d = backoff()
			} else {
				errs = 0
			}
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
		case <-rung:
			active = time.Now()
		case <-t.C:
		}
		t.Stop()
	}
}

// idleFor is how long to sleep before the queue next needs the worker:
// until the earliest run_at or stale lock, at least poll, at most maxIdle.
func idleFor(ctx context.Context, q *sqlc.Queries, poll time.Duration) (time.Duration, error) {
	next, err := q.NextJobIn(ctx, interval(staleAfter))
	if err != nil {
		return 0, err
	}
	if !next.Pending {
		return maxIdle, nil
	}
	d := time.Duration(next.Seconds * float64(time.Second))
	return min(max(d, poll), maxIdle), nil
}

// reaper rate-limits stale-lock reaps across a worker's goroutines.
type reaper struct {
	q     *sqlc.Queries
	every time.Duration
	mu    sync.Mutex
	last  time.Time
}

// due reaps when at least every has passed since the last reap.
func (r *reaper) due(ctx context.Context) {
	r.mu.Lock()
	if time.Since(r.last) < r.every {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.reap(ctx)
}

func (r *reaper) reap(ctx context.Context) {
	r.mu.Lock()
	r.last = time.Now()
	r.mu.Unlock()
	if _, err := ReapStale(ctx, r.q, staleAfter); err != nil && ctx.Err() == nil {
		log.Printf("jobs: reap: %v", err)
	}
}

// wake rouses every idle worker goroutine in this process.
var wake bell

// Wake rouses idle workers in this process. Enqueue and Retry already call
// it; code that changes the jobs table by hand, such as the e2e control
// routes pulling a run_at forward, must call it too or a sleeping worker
// will not notice until the job's old run_at.
func Wake() { wake.ring() }

// bell is a broadcast signal: ring closes the channel every waiter holds.
type bell struct {
	mu sync.Mutex
	ch chan struct{}
}

func (b *bell) wait() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *bell) ring() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

// RunOnce claims and runs at most one job with the given handlers.
func RunOnce(ctx context.Context, q *sqlc.Queries, handlers map[Kind]Handler, lockedBy string) (bool, error) {
	j, ok, err := claim(ctx, q, lockedBy)
	if err != nil || !ok {
		return false, err
	}
	herr := dispatch(ctx, handlers, j)
	if herr != nil && ctx.Err() == nil {
		log.Printf("job failed kind=%s id=%d attempt=%d err=%v", j.Kind, j.ID, j.Attempts+1, herr)
		if j.Attempts+1 >= maxAttempts {
			log.Printf("job dead-lettered kind=%s id=%d", j.Kind, j.ID)
		}
	}
	// Settle even if ctx was cancelled mid-job, or the row stays locked.
	sctx := context.WithoutCancel(ctx)
	var serr error
	for i := 0; i < settleTries; i++ {
		if i > 0 {
			time.Sleep(settleGap)
		}
		if serr = settle(sctx, ctx, q, j, herr); serr == nil {
			break
		}
	}
	return true, serr
}

func settle(sctx, runCtx context.Context, q *sqlc.Queries, j Job, herr error) error {
	switch {
	case herr == nil:
		return q.CompleteJob(sctx, j.ID)
	case runCtx.Err() != nil:
		// Shutdown interrupted the job: give it back without burning an attempt.
		return q.ReleaseJob(sctx, j.ID)
	}
	delay := backoffBase << min(j.Attempts, 20)
	return q.FailJob(sctx, sqlc.FailJobParams{
		ID:        j.ID,
		LastError: pgtype.Text{String: truncateErr(herr.Error()), Valid: true},
		RunAt:     pgtype.Timestamptz{Time: time.Now().Add(delay), Valid: true},
	})
}

// truncateErr cuts on a rune boundary and drops bytes Postgres rejects.
func truncateErr(msg string) string {
	msg = strings.ToValidUTF8(strings.ReplaceAll(msg, "\x00", ""), "?")
	if r := []rune(msg); len(r) > maxErrorLen {
		msg = string(r[:maxErrorLen])
	}
	return msg
}

// ReapStale unlocks jobs held longer than olderThan, e.g. by a crashed worker.
func ReapStale(ctx context.Context, q *sqlc.Queries, olderThan time.Duration) (int64, error) {
	return q.ReapStaleLocks(ctx, interval(olderThan))
}

func dispatch(ctx context.Context, handlers map[Kind]Handler, j Job) (err error) {
	h, ok := handlers[j.Kind]
	if !ok {
		return errors.New("no handler for kind")
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler panic: %v", r)
		}
	}()
	jctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	return h(jctx, j)
}
