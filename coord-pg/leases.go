package coordpg

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/thec1oud/galleon/coord"
	"github.com/thec1oud/galleon/errs"
)

// grant takes a free or expired lease row, adding one to its token, and
// tells waiters and observers. It returns the store's epoch with the token,
// since the schema may have been created again since this node started. When
// the key is held, it returns no token, and how many microseconds the holder's lease has left, if the
// statement's snapshot has the row.
const grant = `
WITH got AS (
	INSERT INTO {leases} AS l (key, token, holder, node, expires_at)
	VALUES ($1, 1, $2, $3, now() + $4::bigint * interval '1 microsecond')
	ON CONFLICT (key) DO UPDATE
		SET token = l.token + 1, holder = excluded.holder, node = excluded.node, expires_at = excluded.expires_at
		WHERE l.holder IS NULL OR l.expires_at <= now()
	RETURNING token
), told AS (
	SELECT pg_notify($5, $6) FROM got
)
SELECT (SELECT token FROM got), (SELECT epoch FROM {meta}), (SELECT count(*) FROM told),
	(SELECT (extract(epoch FROM expires_at - now()) * 1000000)::bigint FROM {leases}
		WHERE key = $1 AND NOT EXISTS (SELECT 1 FROM got))`

// renew extends a lease its holder still has. It never shortens it, so
// that of two renewals at once, the one that began first can't undo the
// other's, which the holder's deadline counts on.
const renew = `
UPDATE {leases} SET expires_at = greatest(expires_at, now() + $3::bigint * interval '1 microsecond')
WHERE key = $1 AND holder = $2 AND expires_at > now()`

// release frees a lease its holder still has, and tells waiters and
// observers.
const release = `
WITH freed AS (
	UPDATE {leases} SET holder = NULL, node = NULL, expires_at = NULL
	WHERE key = $1 AND holder = $2
	RETURNING key
)
SELECT count(*) FROM (SELECT pg_notify($3, $4) FROM freed) told`

type locker struct{ b *Backend }

func (lk locker) TryAcquire(ctx context.Context, key string, ttl time.Duration) (coord.Lease, bool, error) {
	if err := lk.b.ready(); err != nil {
		return nil, false, err
	}
	if err := checkTTL(ttl); err != nil {
		return nil, false, err
	}
	lctx, cancel := limited(ctx)
	defer cancel()
	l, _, err := lk.b.tryAcquire(lctx, key, ttl)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		err = classify(ctx, err) // callTimeout, not the caller's
	}
	if err != nil || l == nil {
		return nil, false, err
	}
	return l, true, nil
}

func (lk locker) Acquire(ctx context.Context, key string, ttl time.Duration) (coord.Lease, error) {
	if err := lk.b.ready(); err != nil {
		return nil, err
	}
	if err := checkTTL(ttl); err != nil {
		return nil, err
	}
	l, err := lk.b.acquire(ctx, key, ttl)
	if err != nil {
		return nil, err
	}
	return l, nil
}

func checkTTL(ttl time.Duration) error {
	if ttl < time.Millisecond {
		return errs.New(errs.InvalidArgument, CodeInvalidArgument, "a lease's ttl must be at least 1ms")
	}
	return nil
}

// maxWait bounds a wait for a lock or a leader change, in case a
// notification is lost in a way the listener can't see. pollTimeout bounds
// each statement of such a wait, so a connection that vanished is given up
// for another, and retryWait is the pause after one that failed.
const (
	maxWait     = 5 * time.Second
	pollTimeout = 10 * time.Second
	retryWait   = time.Second
)

// acquire waits for key, woken when its row changes or its holder's lease
// runs out. It waits through failures of the database that may pass. A
// grant that took the whole TTL to come back is given up, and asked for
// again, so acquire never returns an expired lease.
func (b *Backend) acquire(ctx context.Context, key string, ttl time.Duration) (*lease, error) {
	h := keyHash(key)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		woken := b.waitFor(h)
		pctx, cancel := context.WithTimeout(ctx, pollTimeout)
		l, left, err := b.tryAcquire(pctx, key, ttl)
		cancel()
		wait := maxWait
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, coord.ErrClosed), err != nil && !transient(err):
			return nil, err
		case err != nil:
			b.log.WarnContext(ctx, "coordination lock request failed; retrying", "key", key, "error", err, "in", retryWait)
			woken, wait = nil, retryWait
		case l != nil && l.live():
			return l, nil
		case l != nil:
			b.log.WarnContext(ctx, "coordination lock was granted too late to use; retrying", "key", key, "ttl", ttl, "in", retryWait)
			_ = l.Release(ctx)
			woken, wait = nil, retryWait
		case left >= 0 && left < wait:
			wait = left + time.Millisecond
		}
		t := time.NewTimer(wait)
		select {
		case <-woken:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-b.running.Done():
			t.Stop()
			return nil, coord.ErrClosed
		}
		t.Stop()
	}
}

// tryAcquire grants the lease if key is free. Otherwise it returns how long
// the holder's lease has left, or -1 if it can't tell.
func (b *Backend) tryAcquire(ctx context.Context, key string, ttl time.Duration) (*lease, time.Duration, error) {
	if !b.begin() {
		return nil, 0, coord.ErrClosed
	}
	defer b.loops.Done()
	l := &lease{b: b, key: key, stored: storedKey(key), holder: randomHex(16), ttl: ttl, lost: make(chan struct{})}
	start := time.Now()
	var token, left *int64
	var told int64
	err := b.pool.QueryRow(ctx, b.q.sql(grant), l.stored, l.holder, string(b.node), micros(ttl), b.events, "l"+keyHash(key)).
		Scan(&token, &l.epoch, &told, &left)
	if err != nil {
		if !pgconn.SafeToRetry(err) {
			// The database may have granted it, as when ctx ended meanwhile,
			// or may yet.
			b.loops.Add(1) // Stop still waits for this call
			b.freeLater(l, 5)
		}
		return nil, 0, b.fail(ctx, err)
	}
	if token == nil {
		if left == nil {
			return nil, -1, nil
		}
		return nil, max(time.Duration(*left)*time.Microsecond, 0), nil
	}
	l.token = uint64(*token)
	b.mu.Lock()
	if b.state != stateStarted {
		b.mu.Unlock()
		// Stopped while granting: give it straight back.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_, _ = l.free(fctx)
		return nil, 0, coord.ErrClosed
	}
	b.leases[l] = struct{}{}
	l.extend(start) // under mu, so Stop finds it with its deadline set
	b.mu.Unlock()
	return l, 0, nil
}

// freeLater frees, in the background, a lease whose statement failed on the
// way back. When the row isn't the lease's, it looks again up to retries
// times, in case a grant that was cancelled lands late. If all that fails,
// the row's expiry frees the key. The caller has added to loops for it.
func (b *Backend) freeLater(l *lease, retries int) {
	go func() {
		defer b.loops.Done()
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		pause := 50 * time.Millisecond
		for i := 0; ; i++ {
			freed, err := l.free(ctx)
			if freed || i >= retries || ctx.Err() != nil {
				return
			}
			if err != nil {
				b.log.Warn("coordination lock couldn't be freed", "key", l.key, "error", err)
			}
			select {
			case <-time.After(pause):
			case <-b.running.Done():
				i = retries // look once more, and let Stop go on
			}
			pause *= 2
		}
	}()
}

// lease is a held lease row. Its deadline is measured on this node's
// monotonic clock from just before the statement that granted or last
// renewed it, so it falls before the row's expiry on the database's clock.
type lease struct {
	b      *Backend
	key    string
	stored string // the key as the row has it
	holder string
	token  uint64
	epoch  string
	ttl    time.Duration
	lost   chan struct{}

	mu       sync.Mutex
	deadline time.Time
	timer    *time.Timer
	ended    bool
	freed    bool      // the row is known not to be this lease's any more
	unsure   bool      // a Renew failed on the way back, so the row may outlive deadline
	once     sync.Once // closes lost
}

func (l *lease) Key() string           { return l.key }
func (l *lease) Token() uint64         { return l.token }
func (l *lease) Epoch() string         { return l.epoch }
func (l *lease) Lost() <-chan struct{} { return l.lost }

// guard is how long before its deadline a lease that wasn't renewed ends.
func (l *lease) guard() time.Duration { return min(l.ttl/10, 100*time.Millisecond) }

// live reports whether the lease can still be used.
func (l *lease) live() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.ended && time.Until(l.deadline) > l.guard()
}

// extend moves the deadline to start plus the TTL.
func (l *lease) extend(start time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.extendLocked(start)
}

func (l *lease) extendLocked(start time.Time) {
	if d := start.Add(l.ttl); d.After(l.deadline) {
		l.deadline = d
	}
	at := time.Until(l.deadline) - l.guard()
	if l.timer == nil {
		l.timer = time.AfterFunc(at, l.expire)
	} else {
		l.timer.Reset(at)
	}
}

// expire runs from the timer. A Renew may have moved the deadline since it
// was set.
func (l *lease) expire() {
	l.mu.Lock()
	if l.ended {
		l.mu.Unlock()
		return
	}
	if at := time.Until(l.deadline) - l.guard(); at > 0 {
		l.timer.Reset(at)
		l.mu.Unlock()
		return
	}
	l.endLocked()
	l.mu.Unlock()
	l.lose()
	if l.b.begin() {
		l.b.freeLater(l, 0)
	}
}

// endLocked marks the lease ended, so that nothing renews it. The caller
// calls lose, and only then frees the key.
func (l *lease) endLocked() {
	l.ended = true
	l.timer.Stop()
}

// lose closes Lost and forgets the lease. It comes before the key is freed,
// so Lost is closed when another node takes the key.
func (l *lease) lose() {
	l.once.Do(func() {
		close(l.lost)
		l.b.mu.Lock()
		delete(l.b.leases, l)
		l.b.mu.Unlock()
	})
}

func (l *lease) Renew(ctx context.Context) error {
	l.mu.Lock()
	ended := l.ended
	l.mu.Unlock()
	if ended {
		return coord.ErrLeaseLost
	}
	if err := l.b.ready(); err != nil {
		return err
	}
	start := time.Now()
	vctx, cancel := context.WithTimeout(ctx, vitalTimeout)
	defer cancel()
	tag, err := l.b.vital.Exec(vctx, l.b.q.sql(renew), l.stored, l.holder, micros(l.ttl))
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.unsure = l.unsure || !pgconn.SafeToRetry(err)
		return l.b.fail(ctx, err)
	}
	if l.ended {
		return coord.ErrLeaseLost
	}
	if tag.RowsAffected() == 0 {
		// Expired on the database's clock, and maybe taken over.
		l.endLocked()
		l.freed = true
		l.lose()
		return coord.ErrLeaseLost
	}
	l.extendLocked(start)
	return nil
}

// Release ends the lease and frees its key. If the database can't be told,
// it returns the error, and the key is freed in the background or by its
// expiry; calling it again tries again, until the backend stops.
func (l *lease) Release(ctx context.Context) error {
	l.mu.Lock()
	l.endLocked()
	expired := !time.Now().Before(l.deadline) && !l.unsure
	done := l.freed || expired
	l.mu.Unlock()
	l.lose()
	if done {
		return nil
	}
	_, err := l.free(ctx)
	if err != nil && l.b.begin() {
		l.b.freeLater(l, 0)
	}
	return classify(ctx, err)
}

// free frees the row, if this lease holds it, and reports whether it did.
func (l *lease) free(ctx context.Context) (bool, error) {
	var n int64
	vctx, cancel := context.WithTimeout(ctx, vitalTimeout)
	defer cancel()
	err := l.b.vital.QueryRow(vctx, l.b.q.sql(release), l.stored, l.holder, l.b.events, "l"+keyHash(l.key)).Scan(&n)
	if err == nil {
		l.mu.Lock()
		l.freed = true
		l.mu.Unlock()
	}
	return n > 0, err
}

// ---- leader election ----

type election struct {
	b    *Backend
	name string
}

func (e election) key() string { return "galleon/election/" + e.name }

// Campaign waits for leadership, and renews it every third of
// Config.LeaderTTL until it is released or lost, or the backend stops.
func (e election) Campaign(ctx context.Context) (coord.Lease, error) {
	if err := e.b.ready(); err != nil {
		return nil, err
	}
	ttl := e.b.cfg.LeaderTTL
	l, err := e.b.acquire(ctx, e.key(), ttl)
	if err != nil {
		return nil, err
	}
	go func() {
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		for {
			select {
			case <-l.Lost():
				return
			case <-t.C:
				// A renewal that fails for another reason is tried again
				// at the next tick; the deadline ends the lease if none
				// succeeds in time.
				rctx, cancel := context.WithTimeout(context.Background(), ttl/3)
				err := l.Renew(rctx)
				cancel()
				if errors.Is(err, coord.ErrLeaseLost) || errors.Is(err, coord.ErrClosed) {
					return
				}
			}
		}
	}()
	return l, nil
}

// leader reads who leads, and how long their lease has left.
func (e election) leader(ctx context.Context) (coord.NodeID, time.Duration, error) {
	var node string
	var left int64
	err := e.b.pool.QueryRow(ctx, e.b.q.sql(`
SELECT node, (extract(epoch FROM expires_at - now()) * 1000000)::bigint FROM {leases}
WHERE key = $1 AND holder IS NOT NULL AND expires_at > now()`), storedKey(e.key())).Scan(&node, &left)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", -1, nil
	}
	if err != nil {
		return "", 0, e.b.fail(ctx, err)
	}
	return coord.NodeID(node), time.Duration(left) * time.Microsecond, nil
}

func (e election) Leader(ctx context.Context) (coord.NodeID, bool, error) {
	if err := e.b.ready(); err != nil {
		return "", false, err
	}
	id, _, err := e.leader(ctx)
	return id, id != "", err
}

// Observe reads the leader whenever its lease row changes or runs out. A
// read that fails is tried again after a second.
func (e election) Observe(ctx context.Context) <-chan coord.NodeID {
	out := make(chan coord.NodeID)
	if e.b.ready() != nil {
		close(out)
		return out
	}
	h := keyHash(e.key())
	go func() {
		defer close(out)
		first := true
		var last coord.NodeID
		for {
			woken := e.b.waitFor(h)
			pctx, cancel := context.WithTimeout(ctx, pollTimeout)
			id, left, err := e.leader(pctx)
			cancel()
			wait := maxWait
			switch {
			case err != nil:
				if ctx.Err() != nil || errors.Is(err, coord.ErrClosed) {
					return
				}
				wait = retryWait
			case first || id != last:
				select {
				case out <- id:
				case <-ctx.Done():
					return
				case <-e.b.running.Done():
					return
				}
				first, last = false, id
				continue // read again: the leader may have changed while we were sending
			case left >= 0 && left < wait:
				wait = left + time.Millisecond
			}
			t := time.NewTimer(wait)
			select {
			case <-woken:
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return
			case <-e.b.running.Done():
				t.Stop()
				return
			}
			t.Stop()
		}
	}()
	return out
}
