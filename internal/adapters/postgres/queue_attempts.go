package postgres

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// maxAttemptBatch bounds the attempts one coalesced statement claims, renews
// or releases. It covers a rebuild Step's whole lease window (Concurrency plus
// three 160-Version batches) at the default concurrency in one statement.
const maxAttemptBatch = 512

type attemptKey struct{ organization, kind, workID, documentID string }

func compareAttemptKeys(a, b attemptKey) int {
	return cmp.Or(cmp.Compare(a.organization, b.organization), cmp.Compare(a.kind, b.kind),
		cmp.Compare(a.workID, b.workID), cmp.Compare(a.documentID, b.documentID))
}

// heldAttempt is a claimed attempt and its fencing token.
type heldAttempt struct {
	key   attemptKey
	token int64
}

func attemptArrays(keys []attemptKey) (orgs, kinds, works, documents []string) {
	orgs, kinds, works, documents = make([]string, len(keys)), make([]string, len(keys)), make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		orgs[i], kinds[i], works[i], documents[i] = k.organization, k.kind, k.workID, k.documentID
	}
	return orgs, kinds, works, documents
}

func heldArrays(held []heldAttempt) (orgs, kinds, works, documents []string, tokens []int64) {
	keys := make([]attemptKey, len(held))
	tokens = make([]int64, len(held))
	for i, h := range held {
		keys[i], tokens[i] = h.key, h.token
	}
	orgs, kinds, works, documents = attemptArrays(keys)
	return orgs, kinds, works, documents, tokens
}

func collectAttemptKeys(rows pgx.Rows, token bool) (map[attemptKey]int64, error) {
	defer rows.Close()
	out := map[attemptKey]int64{}
	for rows.Next() {
		var k attemptKey
		var t int64
		dest := []any{&k.organization, &k.kind, &k.workID, &k.documentID}
		if token {
			dest = append(dest, &t)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out[k] = t
	}
	return out, rows.Err()
}

// claimQueueAttempts takes over or inserts one row per distinct key, in key order
// so concurrent claimers lock shared rows in one order, and returns each
// key's new fencing token.
func claimQueueAttempts(ctx context.Context, pool *pgxpool.Pool, keys []attemptKey, lease time.Duration) (map[attemptKey]int64, error) {
	orgs, kinds, works, documents := attemptArrays(keys)
	rows, err := pool.Query(ctx, `INSERT INTO queue_document_attempts(organization,kind,work_id,document_id,token,lease_until)
SELECT k.organization,k.kind,k.work_id,k.document_id,nextval('queue_document_attempt_tokens'),clock_timestamp()+make_interval(secs => $5::double precision)
FROM unnest($1::text[],$2::text[],$3::text[],$4::text[]) k(organization,kind,work_id,document_id)
ORDER BY k.organization,k.kind,k.work_id,k.document_id
ON CONFLICT (organization,kind,work_id,document_id) DO UPDATE
SET token=EXCLUDED.token,
    lease_until=clock_timestamp()+make_interval(secs => $5::double precision)
RETURNING organization,kind,work_id,document_id,token`, orgs, kinds, works, documents, lease.Seconds())
	if err != nil {
		return nil, err
	}
	return collectAttemptKeys(rows, true)
}

// renewQueueAttempts extends the leases whose fencing token still holds the row and
// returns the keys it renewed; a missing key lost its row to another attempt.
func renewQueueAttempts(ctx context.Context, pool *pgxpool.Pool, held []heldAttempt, lease time.Duration) (map[attemptKey]int64, error) {
	orgs, kinds, works, documents, tokens := heldArrays(held)
	rows, err := pool.Query(ctx, `UPDATE queue_document_attempts a
SET lease_until=clock_timestamp()+make_interval(secs => $6::double precision)
FROM unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::bigint[]) k(organization,kind,work_id,document_id,token)
WHERE (a.organization,a.kind,a.work_id,a.document_id,a.token)=(k.organization,k.kind,k.work_id,k.document_id,k.token)
RETURNING a.organization,a.kind,a.work_id,a.document_id`, orgs, kinds, works, documents, tokens, lease.Seconds())
	if err != nil {
		return nil, err
	}
	return collectAttemptKeys(rows, false)
}

// releaseQueueAttempts deletes the rows whose fencing token still holds them and
// returns the keys it released.
func releaseQueueAttempts(ctx context.Context, pool *pgxpool.Pool, held []heldAttempt) (map[attemptKey]int64, error) {
	orgs, kinds, works, documents, tokens := heldArrays(held)
	rows, err := pool.Query(ctx, `DELETE FROM queue_document_attempts a
USING unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::bigint[]) k(organization,kind,work_id,document_id,token)
WHERE (a.organization,a.kind,a.work_id,a.document_id,a.token)=(k.organization,k.kind,k.work_id,k.document_id,k.token)
RETURNING a.organization,a.kind,a.work_id,a.document_id`, orgs, kinds, works, documents, tokens)
	if err != nil {
		return nil, err
	}
	return collectAttemptKeys(rows, false)
}

type laneResult struct {
	token int64
	err   error
}

type laneRequest[T comparable] struct {
	item  T
	taken bool // guarded by the lane's mutex
	done  chan laneResult
}

// attemptLane group-commits one kind of attempt write. The first request
// flushes at once; requests arriving while a statement is in flight share the
// next one. Nothing waits on a clock, so a lone request costs what it did alone.
type attemptLane[T comparable] struct {
	mu      sync.Mutex
	queue   []*laneRequest[T]
	running bool
	timeout time.Duration
	flush   func(context.Context, []T) []laneResult
}

// do submits item and waits for its outcome. A request still queued when ctx
// ends is withdrawn without effects; one already sent waits for its statement,
// which its own timeout bounds, so a claim is never left behind unreleased.
func (l *attemptLane[T]) do(ctx context.Context, item T) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	req := &laneRequest[T]{item: item, done: make(chan laneResult, 1)}
	l.mu.Lock()
	l.queue = append(l.queue, req)
	if !l.running {
		l.running = true
		go l.drain()
	}
	l.mu.Unlock()
	select {
	case out := <-req.done:
		return out.token, out.err
	case <-ctx.Done():
	}
	l.mu.Lock()
	if !req.taken {
		l.queue = slices.DeleteFunc(l.queue, func(r *laneRequest[T]) bool { return r == req })
		l.mu.Unlock()
		return 0, ctx.Err()
	}
	l.mu.Unlock()
	out := <-req.done
	return out.token, out.err
}

// take removes up to maxAttemptBatch queued requests with distinct items, in
// arrival order. A repeated item waits for the next statement, since one
// upsert cannot affect the same row twice.
func (l *attemptLane[T]) take() []*laneRequest[T] {
	batch := make([]*laneRequest[T], 0, min(len(l.queue), maxAttemptBatch))
	seen := make(map[T]bool, cap(batch))
	rest := l.queue[:0]
	for _, req := range l.queue {
		if len(batch) == maxAttemptBatch || seen[req.item] {
			rest = append(rest, req)
			continue
		}
		seen[req.item] = true
		req.taken = true
		batch = append(batch, req)
	}
	clear(l.queue[len(rest):])
	l.queue = rest
	return batch
}

func (l *attemptLane[T]) drain() {
	for {
		l.mu.Lock()
		batch := l.take()
		if len(batch) == 0 {
			l.running = false
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		items := make([]T, len(batch))
		for i, req := range batch {
			items[i] = req.item
		}
		ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
		results := l.flush(ctx, items)
		cancel()
		for i, req := range batch {
			req.done <- results[i]
		}
	}
}

// trackedAttempt is a claimed attempt the shared renewal keeps alive until
// its Track call releases it.
type trackedAttempt struct {
	held   heldAttempt
	failed func(step string, err error)
}

// attemptBatcher coalesces the claims, renewals and releases of every
// concurrent Track call of one QueueTracker. Each attempt keeps its own row,
// fencing token and lease window, so readers and previous binaries see the
// same observations; only the statements carrying them are shared.
type attemptBatcher struct {
	pool     *pgxpool.Pool
	lease    time.Duration
	claims   attemptLane[attemptKey]
	releases attemptLane[heldAttempt]
	mu       sync.Mutex
	tracked  map[*trackedAttempt]struct{}
	renewing bool
}

func newAttemptBatcher(pool *pgxpool.Pool, lease time.Duration) *attemptBatcher {
	b := &attemptBatcher{pool: pool, lease: lease, tracked: map[*trackedAttempt]struct{}{}}
	b.claims = attemptLane[attemptKey]{timeout: lease, flush: b.flushClaims}
	b.releases = attemptLane[heldAttempt]{timeout: lease, flush: b.flushReleases}
	return b
}

func (b *attemptBatcher) flushClaims(ctx context.Context, keys []attemptKey) []laneResult {
	out := make([]laneResult, len(keys))
	tokens, err := claimQueueAttempts(ctx, b.pool, keys, b.lease)
	for i, k := range keys {
		token, ok := tokens[k]
		switch {
		case err != nil:
			out[i].err = err
		case !ok:
			out[i].err = pgx.ErrNoRows
		default:
			out[i].token = token
		}
	}
	return out
}

func (b *attemptBatcher) flushReleases(ctx context.Context, held []heldAttempt) []laneResult {
	out := make([]laneResult, len(held))
	ordered := slices.SortedFunc(slices.Values(held), func(x, y heldAttempt) int { return compareAttemptKeys(x.key, y.key) })
	released, err := releaseQueueAttempts(ctx, b.pool, ordered)
	for i, h := range held {
		if _, ok := released[h.key]; err == nil && !ok {
			out[i].err = errLeaseLost
		} else {
			out[i].err = err
		}
	}
	return out
}

// hold keeps an attempt renewed until drop.
func (b *attemptBatcher) hold(a *trackedAttempt) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tracked[a] = struct{}{}
	if !b.renewing {
		b.renewing = true
		go b.renew()
	}
}

// drop stops renewing an attempt; its Track call releases it next.
func (b *attemptBatcher) drop(a *trackedAttempt) {
	b.mu.Lock()
	delete(b.tracked, a)
	b.mu.Unlock()
}

func (b *attemptBatcher) holds(a *trackedAttempt) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.tracked[a]
	return ok
}

// renew extends every held lease each interval, maxAttemptBatch per
// statement, while any attempt is held. An attempt claimed between two ticks
// is renewed within one interval, as its own renewal loop did.
func (b *attemptBatcher) renew() {
	ticker := time.NewTicker(max(b.lease/3, 10*time.Millisecond))
	defer ticker.Stop()
	for range ticker.C {
		if !b.renewOnce() {
			return
		}
	}
}

// renewOnce renews the held leases once and reports whether any remain held.
func (b *attemptBatcher) renewOnce() bool {
	b.mu.Lock()
	if len(b.tracked) == 0 {
		b.renewing = false
		b.mu.Unlock()
		return false
	}
	attempts := make([]*trackedAttempt, 0, len(b.tracked))
	for a := range b.tracked {
		attempts = append(attempts, a)
	}
	b.mu.Unlock()
	slices.SortFunc(attempts, func(x, y *trackedAttempt) int { return compareAttemptKeys(x.held.key, y.held.key) })
	for chunk := range slices.Chunk(attempts, maxAttemptBatch) {
		held := make([]heldAttempt, len(chunk))
		for i, a := range chunk {
			held[i] = a.held
		}
		ctx, cancel := context.WithTimeout(context.Background(), b.lease)
		renewed, err := renewQueueAttempts(ctx, b.pool, held, b.lease)
		cancel()
		for _, a := range chunk {
			if _, ok := renewed[a.held.key]; ok && err == nil {
				continue
			}
			// A release racing this renewal is not a failure of either.
			if !b.holds(a) {
				continue
			}
			if err != nil {
				a.failed("renew", err)
				continue
			}
			a.failed("renew", errLeaseLost)
			b.drop(a)
		}
	}
	return true
}
